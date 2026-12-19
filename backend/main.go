// Media Viewer Server - Complete Go Implementation with Security & Performance
// Build (console app):      go build -ldflags "-s -w" -o media-server.exe .
// Build (Windows tray mode): go build -ldflags "-s -w -H windowsgui" -o media-server.exe .
//   The -H windowsgui build has no console window â€” the app runs in the system
//   tray, logs to server.log, and offers an on-demand console via tray > Show Window.
// This creates a single executable with all dependencies included

package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/disintegration/imaging"
	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	_ "golang.org/x/image/webp"
)

// ============================================================
// Configuration
// ============================================================

type Config struct {
	Port             int               `json:"port"`
	Directories      map[string]string `json:"directories"`
	ThumbnailDir     string            `json:"thumbnail_dir"`
	WatchDirectories bool              `json:"watch_directories"`
	Mode             string            `json:"mode"` // "debug" or "release"

	// Security & Performance settings
	RateLimitRPS               int      `json:"rate_limit_rps"`                 // Requests per second (default: 100)
	RateLimitBurst             int      `json:"rate_limit_burst"`               // Burst size (default: 20)
	MaxConcurrent              int      `json:"max_concurrent"`                 // Max concurrent connections (default: 50)
	ConnLimitAcquireTimeoutSec int      `json:"conn_limit_acquire_timeout_sec"` // Seconds to wait for a connection slot before 503 (default: 5)
	ThumbnailWorkers           int      `json:"thumbnail_workers"`              // Thumbnail worker count (default: 5)
	ThumbScaleFactor           float64  `json:"thumb_scale_factor"`             // Thumbnail scale factor (default: 0.5 = 50%)
	ThumbMaxWidth              int      `json:"thumb_max_width"`                // Thumbnail max width in pixels (default: 400)
	ThumbMaxHeight             int      `json:"thumb_max_height"`               // Thumbnail max height in pixels (default: 300)
	RequestTimeoutSec          int      `json:"request_timeout_sec"`            // Request timeout in seconds (default: 30)
	MaxRequestMB               int      `json:"max_request_mb"`                 // Max request body size in MB (default: 10)
	TrustedProxies             []string `json:"trusted_proxies"`                // IPs of trusted reverse proxies (default: ["127.0.0.1", "::1"])
	MaxThumbnailMB             int      `json:"max_thumbnail_mb"`               // Max file size for thumbnail generation in MB (default: 100)
	ThumbnailCacheMB           int      `json:"thumbnail_cache_mb"`             // Max total size of the on-disk thumbnail/responsive cache in MB; 0 = unlimited (default: 4096). The old hard 2 GiB cap evicted live thumbnails on large libraries, forcing repeated rebuilds.

	// Write rate timeout settings
	// A connection is only terminated when it makes NO write progress during a
	// check window after the grace period (stalled), or crawls below
	// MinWriteRateBytes/sec for sustained windows. The floor is deliberately
	// low: the point is to evict stalled/trickle hogs, not to kill mobile/WiFi
	// clients legitimately streaming at 100-400 KB/s. A too-high floor killed
	// real clients mid-download and took their whole keep-alive connection with
	// them, which looked like "the whole server is slow" to the browser.
	WriteTimeoutSec   int `json:"write_timeout_sec"`    // Grace period (seconds) before rate/stall enforcement starts (default: 30)
	MinWriteRateBytes int `json:"min_write_rate_bytes"` // Minimum sustained bytes/sec before a *progressing* stream is killed (default: 51200 = 50 KB/s; 0 disables monitoring entirely)

	// Responsive Image settings
	ResponsiveBuckets []int `json:"responsive_buckets"` // Size buckets for responsive images (default: [320, 640, 768, 1024, 1280, 1536, 1920, 2048])
	EnablePreloading  bool  `json:"enable_preloading"`  // Enable prev/next image preloading for mobile (default: true)

	// Preload settings
	PreloadDesktopDefault int `json:"preload_desktop_default"` // Default preload count for desktop (default: 3)
	PreloadMobileDefault  int `json:"preload_mobile_default"`  // Default preload count for mobile (default: 1)
	MaxPreloadCount       int `json:"max_preload_count"`       // Maximum allowed preload count (default: 5)

	// Rescan settings
	RescanIntervalSec int `json:"rescan_interval_sec"` // Seconds between automatic directory rescans (default: 600 = 10 min)

	// Index settings
	IndexPath      string `json:"index_path"`       // Directory for index files (default: "./index")
	IndexOnStartup string `json:"index_on_startup"` // "always" | "fallback" | "never" (default: "always")
	// Gotify push notifications
	Gotify GotifyConfig `json:"gotify"`

	// Discord bot notifications
	Discord DiscordConfig `json:"discord"`

	// Authentication (optional; disabled = all sections public)
	Auth AuthConfig `json:"auth"`
}

// rawDiscordConfig mirrors DiscordConfig with a *bool for Enabled.
type rawDiscordConfig struct {
	Enabled     *bool  `json:"enabled"`
	BotToken    string `json:"bot_token"`
	RecipientID string `json:"recipient_id"`
	CooldownSec int    `json:"cooldown_sec"`
}

// mediaCacheControlPublic is the cache policy for PUBLIC /api/media and /api/thumbnail
// responses. Files are addressed by mutable relative paths, so responses must
// never be marked `immutable` â€” an in-place edit (same path, new bytes) would
// otherwise stay invisible to clients for the full max-age window. The client
// versions URLs with ?v=<mtime> for files whose mtime it knows (see
// getThumbnailUrl/getMediaUrl); without `immutable`, a browser may also
// revalidate after max-age expires.
const mediaCacheControlPublic = "public, max-age=604800"

// setFileVersionHeaders stamps X-File-Mtime (unix seconds) on a response so
// clients can version future requests for the same path. Never fails â€”
// versioning is best-effort and stat errors are ignored on purpose.
func setFileVersionHeaders(c *gin.Context, path string) {
	// A ?v=<mtime>-stamped URL means the client already knows the mtime
	// (it versions URLs from a previous X-File-Mtime) — skip the stat.
	// On SMB that is one metadata round-trip saved per steady-state media
	// request before the first byte of image data flows.
	if c.Query("v") != "" {
		return
	}
	if info, err := os.Stat(path); err == nil {
		c.Header("X-File-Mtime", strconv.FormatInt(info.ModTime().Unix(), 10))
	}
}

// setFileVersionHeadersFromInfo stamps X-File-Mtime from an already-fetched
// FileInfo. On network mounts each stat is a 30-150ms metadata round-trip;
// the media handlers already stat the file (404 check / Content-Length), so
// re-stating it for the version header doubles the metadata cost per image
// before a single byte of image data is sent.
func setFileVersionHeadersFromInfo(c *gin.Context, info os.FileInfo) {
	if info != nil {
		c.Header("X-File-Mtime", strconv.FormatInt(info.ModTime().Unix(), 10))
	}
}

// Section constants
const (
	SectionImages = "images"
	SectionManga  = "manga"
	SectionHManga = "h-manga"
)

var currentConfig *Config
var gotifyNotifier *GotifyNotifier
var discordNotifier *DiscordNotifier
var configFilePath string
var configMu sync.Mutex

// debugMode is a lock-free snapshot of currentConfig.Mode == "debug", flipped
// once at startup after config load. debugLog reads it on hot serving paths
// (thumbnail cache-hits, static-file NoRoute) where acquiring configMu would
// serialize traffic that was previously lock-free. Mode is never mutated
// after startup, so an atomic bool is sufficient and avoids the race the
// raw `currentConfig.Mode` read would otherwise have with config writers.
var debugMode atomic.Bool

// getCurrentConfig returns a snapshot of currentConfig under configMu. Use
// this for any read of currentConfig that may race with a write (e.g. an API
// toggle mutating the config). The returned pointer is the live *Config; do
// not mutate it without holding configMu â€” treat it as read-only.
func getCurrentConfig() *Config {
	configMu.Lock()
	defer configMu.Unlock()
	return currentConfig
}

// getGotifyNotifier returns a snapshot of the current gotifyNotifier pointer
// under configMu. Callers must nil-check the returned value before using it.
// A concurrent toggle/reset may nil the package var after this returns, but
// the caller's snapshot stays valid until the notifier's Stop() completes.
func getGotifyNotifier() *GotifyNotifier {
	configMu.Lock()
	defer configMu.Unlock()
	return gotifyNotifier
}

// getDiscordNotifier returns a snapshot of the current discordNotifier pointer
// under configMu. Callers must nil-check the returned value before using it.
func getDiscordNotifier() *DiscordNotifier {
	configMu.Lock()
	defer configMu.Unlock()
	return discordNotifier
}

// trayLogFile is the file that receives logs in tray mode (GUI-subsystem build).
// Set in main() when useTrayEarly is true. showConsoleWindow (windows) uses it
// to build an io.MultiWriter so opening the on-demand console does not stop
// server.log from receiving new entries.
var trayLogFile *os.File

// trayLogWriter is the buffered, thread-safe log writer used in tray mode.
// It wraps a bufio.Writer whose underlying writer is swappable at runtime, so
// showConsoleWindow can attach the on-demand console (via SetUnderlying with an
// io.MultiWriter) WITHOUT losing the buffer or racing with concurrent writers.
// All Write/Flush/SetUnderlying access is serialized by mu, making it safe for
// the periodic flush goroutine, log.Printf callers, and gin's logger to use
// concurrently. Set in main() when useTrayEarly is true.
var trayLogWriter *syncBufferedWriter

// syncBufferedWriter is a concurrency-safe buffered writer. bufio.Writer is not
// safe for concurrent use; this wrapper serializes Write, Flush, and
// SetUnderlying under a mutex. The underlying writer can be swapped at runtime
// (used to attach an on-demand console while preserving the buffer).
type syncBufferedWriter struct {
	mu  sync.Mutex
	buf *bufio.Writer
	w   io.Writer // current underlying writer (buf wraps this)
}

func newSyncBufferedWriter(w io.Writer, size int) *syncBufferedWriter {
	return &syncBufferedWriter{buf: bufio.NewWriterSize(w, size), w: w}
}

// Write implements io.Writer. Serialized with Flush/SetUnderlying by mu.
func (s *syncBufferedWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

// Flush flushes the buffer to the underlying writer. Thread-safe.
func (s *syncBufferedWriter) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Flush()
}

// SetUnderlying swaps the underlying writer and flushes any buffered data to
// the OLD writer first (so nothing is lost). The new writer receives all
// subsequent writes. Thread-safe; used by showConsoleWindow to attach the
// on-demand console via an io.MultiWriter while keeping the buffer in front.
func (s *syncBufferedWriter) SetUnderlying(w io.Writer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.buf.Flush(); err != nil {
		return err
	}
	s.w = w
	s.buf.Reset(w)
	return nil
}

// exeRelativeBaseDir caches the executable directory for path resolution.
// Computed once at startup to avoid repeated os.Executable calls.
var exeRelativeBaseDir string

func init() {
	// Compute exe directory once at init time
	if execPath, err := os.Executable(); err == nil {
		exeRelativeBaseDir = filepath.Dir(execPath)
	} else {
		// Fallback: use current working directory
		if cwd, err := os.Getwd(); err == nil {
			exeRelativeBaseDir = cwd
		} else {
			exeRelativeBaseDir = "."
		}
	}
}

func saveConfig() error {
	if configFilePath == "" {
		return fmt.Errorf("config file path not set")
	}
	// Hold the lock through the entire copy + path conversion + marshal so a
	// concurrent writer to currentConfig (e.g. an API toggle mutating
	// Directories) cannot race on the shallow-copied Directories map during
	// serialization. The file I/O is performed outside the lock using the
	// local jsonData slice, which is safe since no other goroutine can reach it.
	configMu.Lock()
	// Create a copy of the config to save, converting exe-relative absolute
	// paths back to relative paths for human-readable config files.
	saveCfg := *currentConfig
	// Deep-copy the Directories map so the copy can't be mutated mid-marshal by a
	// concurrent writer holding currentConfig while we unlock for the file write.
	saveCfg.Directories = make(map[string]string, len(currentConfig.Directories))
	for k, v := range currentConfig.Directories {
		saveCfg.Directories[k] = v
	}
	saveCfg.ThumbnailDir = pathToExeRelative(saveCfg.ThumbnailDir)
	saveCfg.IndexPath = pathToExeRelative(saveCfg.IndexPath)
	saveCfg.Gotify.DataDir = pathToExeRelative(saveCfg.Gotify.DataDir)
	saveCfg.Gotify.BinaryPath = pathToExeRelative(saveCfg.Gotify.BinaryPath)

	jsonData, err := json.MarshalIndent(saveCfg, "", "  ")
	// Discord has no file paths; nothing extra to convert.
	configMu.Unlock()
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	// L1: unique scratch name. The write happens after configMu is released, so
	// two concurrent savers used to share "<config>.tmp" and could interleave —
	// the loser's rename then published the winner's bytes, or a half-written
	// temp file was renamed by the other goroutine.
	tmpPath := cacheTempPath(configFilePath)
	// S-2: 0600, not 0644. This very file receives the auto-created Gotify app
	// token (persistAppToken) and, when configured, the Discord bot token. On
	// the Docker deploy the config is bind-mounted from the host, where 0644
	// made those secrets world-readable to any local account.
	if err := os.WriteFile(tmpPath, jsonData, 0600); err != nil {
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := os.Rename(tmpPath, configFilePath); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("rename temp config: %w", err)
	}
	log.Printf("[CONFIG] Saved config to %s", configFilePath)
	return nil
}

func debugLog(format string, v ...interface{}) {
	if debugMode.Load() {
		log.Printf("[DEBUG] "+format, v...)
	}
}

// scanTimeoutDuration returns the per-scan context timeout. Scanning a large
// media library over CIFS/NFS can take far longer than the 5-minute default,
// so deployments can raise it via MV_SCAN_TIMEOUT_SEC (seconds, 0 = default).
// All image-scan call sites (startup, fallback, rescan, incremental, API)
// share this value.
func scanTimeoutDuration() time.Duration {
	if v := os.Getenv("MV_SCAN_TIMEOUT_SEC"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return 5 * time.Minute
}

func DefaultConfig() *Config {
	return &Config{
		Port:                       3000,
		Directories:                make(map[string]string),
		ThumbnailDir:               "./.thumbnails",
		WatchDirectories:           true,
		Mode:                       "release",
		RateLimitRPS:               100,
		RateLimitBurst:             20,
		MaxConcurrent:              50,
		ConnLimitAcquireTimeoutSec: 5,
		ThumbnailWorkers:           5,
		ThumbScaleFactor:           0.5,
		ThumbMaxWidth:              400,
		ThumbMaxHeight:             300,
		RequestTimeoutSec:          30,
		MaxRequestMB:               10,
		TrustedProxies:             []string{"127.0.0.1", "::1"},
		MaxThumbnailMB:             100,
		ThumbnailCacheMB:           4096,
		WriteTimeoutSec:            30,
		MinWriteRateBytes:          51200, // 50 KB/s — stalled (zero-progress) or sub-floor trickle streams are terminated; progressing streams above it are left alone
		ResponsiveBuckets:          []int{320, 640, 768, 1024, 1280, 1536, 1920, 2048},
		EnablePreloading:           true,
		PreloadDesktopDefault:      3,
		PreloadMobileDefault:       1,
		MaxPreloadCount:            5,
		RescanIntervalSec:          600, // 10 minutes
		IndexPath:                  "./index",
		IndexOnStartup:             "always",
		Gotify: GotifyConfig{
			Enabled:         false,
			Port:            8180,
			AdminUser:       "admin",
			AdminPass:       "admin",
			DataDir:         "./gotify-data",
			CooldownSec:     3600,
			DefaultPriority: 5,
		},
		Discord: DiscordConfig{
			Enabled:     false,
			CooldownSec: 3600,
		},
		Auth: AuthConfig{
			Enabled:           false,
			AllowRegistration: true,
			AdminListenAddr:   ":3001",
		},
	}
}

// calculateBucket finds the appropriate size bucket for responsive images
// Uses the minimum of width/height to handle orientation changes.
// When height is 0 (width-only mode, used for vertical strip readers),
// bucket is based solely on width â€” no height constraint.
func calculateBucket(width, height int, buckets []int) int {
	if len(buckets) == 0 {
		buckets = []int{320, 640, 768, 1024, 1280, 1536, 1920, 2048}
	}

	// Width-only mode: constrain by width alone (manga/h-manga vertical strip readers)
	if height <= 0 {
		for _, bucket := range buckets {
			if bucket >= width {
				return bucket
			}
		}
		return buckets[len(buckets)-1]
	}

	// Use minimum dimension to handle orientation changes gracefully
	minDim := width
	if height < minDim {
		minDim = height
	}

	// Find the smallest bucket that fits
	for _, bucket := range buckets {
		if bucket >= minDim {
			return bucket
		}
	}

	// If larger than all buckets, return largest
	return buckets[len(buckets)-1]
}

// isMobileUserAgent checks if the request is from a mobile device
func isMobileUserAgent(userAgent string) bool {
	ua := strings.ToLower(userAgent)
	mobilePatterns := []string{
		"mobile", "android", "iphone", "ipad", "ipod", "windows phone",
		"blackberry", "webos", "silk", "opera mini", "opera mobi",
	}
	for _, pattern := range mobilePatterns {
		if strings.Contains(ua, pattern) {
			return true
		}
	}
	return false
}

// addPreloadHeaders adds X-Preload-Previous, X-Preload-Next, and Link headers for mobile preloading
// Uses actual next/prev paths passed from frontend based on current sorting
// endpoint should be "/api/thumbnail" or "/api/media" depending on which endpoint was called
// Deprecated: Use addPreloadHeadersWithCount instead
func addPreloadHeaders(c *gin.Context, endpoint, currentPath, section string, bucket, currentIndex, total int, nextPath, prevPath string, width, height int, dpr float64) {
	// Convert single paths to arrays for backward compatibility
	var nextPaths, prevPaths []string
	if nextPath != "" {
		nextPaths = []string{nextPath}
	}
	if prevPath != "" {
		prevPaths = []string{prevPath}
	}
	// Default to 1 preload for backward compatibility
	addPreloadHeadersWithCount(c, endpoint, currentPath, section, bucket, currentIndex, total, 1, nextPaths, prevPaths, width, height, dpr)
}

// addPreloadHeadersWithCount adds X-Preload-Previous, X-Preload-Next, and Link headers with configurable preload count
// preloadCount determines how many images ahead/behind to preload (1 = just immediate neighbors)
// nextPaths and prevPaths are arrays of paths for each preload index ahead/behind
func addPreloadHeadersWithCount(c *gin.Context, endpoint, currentPath, section string, bucket, currentIndex, total, preloadCount int, nextPaths, prevPaths []string, width, height int, dpr float64) {
	debugLog("[PRELOAD] Called: endpoint=%s, currentPath=%s, index=%d, total=%d, preloadCount=%d, nextPaths=%d, prevPaths=%d",
		endpoint, currentPath, currentIndex, total, preloadCount, len(nextPaths), len(prevPaths))

	if total <= 0 || currentIndex < 0 || currentIndex >= total {
		debugLog("[PRELOAD] Skipped: total=%d, currentIndex=%d", total, currentIndex)
		return
	}

	// Ensure preloadCount is at least 1
	if preloadCount < 1 {
		preloadCount = 1
	}

	// Use the same endpoint as the request to ensure preloaded URLs match
	sectionParam := ""
	if section != "" && section != SectionImages {
		sectionParam = "&section=" + section
	}
	// Note: We don't include bucket parameter in preload URLs because
	// the client doesn't know the bucket when making the actual request
	// The server will calculate it from width/height parameters
	_ = bucket // bucket is calculated server-side, don't include in URL

	// Build arrays of preload URLs for multiple preloads
	var prevURLs []string
	var nextURLs []string

	// Calculate previous indices (up to preloadCount)
	for i := 1; i <= preloadCount; i++ {
		if currentIndex-i >= 0 {
			// Get the appropriate path from prevPaths array (index i-1 for the 1st previous, etc.)
			prevPath := ""
			if i-1 < len(prevPaths) {
				prevPath = prevPaths[i-1]
			}
			if prevPath != "" {
				prevIndex := currentIndex - i
				// Build URL matching what the client will actually request
				// Width-only mode (height == 0): omit height for vertical strip readers
				dimsStr := fmt.Sprintf("width=%d&dpr=%.1f", width, dpr)
				if height > 0 {
					dimsStr = fmt.Sprintf("width=%d&height=%d&dpr=%.1f", width, height, dpr)
				}
				prevURL := fmt.Sprintf("%s/%s?%s&nocache=1&index=%d&total=%d%s",
					endpoint, encodePath(prevPath), dimsStr, prevIndex, total, sectionParam)
				prevURLs = append(prevURLs, prevURL)
			}
		}
	}

	// Calculate next indices (up to preloadCount)
	for i := 1; i <= preloadCount; i++ {
		if currentIndex+i < total {
			// Get the appropriate path from nextPaths array (index i-1 for the 1st next, etc.)
			nextPath := ""
			if i-1 < len(nextPaths) {
				nextPath = nextPaths[i-1]
			}
			if nextPath != "" {
				nextIndex := currentIndex + i
				// Build URL matching what the client will actually request
				// Width-only mode (height == 0): omit height for vertical strip readers
				dimsStr := fmt.Sprintf("width=%d&dpr=%.1f", width, dpr)
				if height > 0 {
					dimsStr = fmt.Sprintf("width=%d&height=%d&dpr=%.1f", width, height, dpr)
				}
				nextURL := fmt.Sprintf("%s/%s?%s&nocache=1&index=%d&total=%d%s",
					endpoint, encodePath(nextPath), dimsStr, nextIndex, total, sectionParam)
				nextURLs = append(nextURLs, nextURL)
			}
		}
	}

	// Set headers - only the immediate previous/next for single URL headers
	// (maintaining backward compatibility with existing clients)
	if len(prevURLs) > 0 {
		c.Header("X-Preload-Previous", prevURLs[0])
		log.Printf("[PRELOAD DEBUG] Set X-Preload-Previous: %s", prevURLs[0])
	}

	if len(nextURLs) > 0 {
		c.Header("X-Preload-Next", nextURLs[0])
		// Don't send Link header - the client handles preloading via X-Preload headers
		log.Printf("[PRELOAD DEBUG] Set X-Preload-Next: %s", nextURLs[0])
	}

	// Set additional headers for multiple preloads if count > 1
	if preloadCount > 1 {
		// Join all URLs with commas for multi-value headers
		if len(prevURLs) > 1 {
			c.Header("X-Preload-Previous-All", strings.Join(prevURLs, ","))
		}
		if len(nextURLs) > 1 {
			c.Header("X-Preload-Next-All", strings.Join(nextURLs, ","))
		}
	}
}

// calculateSequentialPath generates the path for a sequential index
// This is a simple implementation that assumes numeric filenames
// In a real scenario, this would need access to the file list
// Returns empty string if the filename doesn't follow a clear sequential pattern
func calculateSequentialPath(currentPath string, targetIndex int) string {
	// Extract directory and filename
	dir := filepath.Dir(currentPath)
	base := filepath.Base(currentPath)
	ext := filepath.Ext(base)
	nameWithoutExt := strings.TrimSuffix(base, ext)

	// Try to find a numeric pattern in the filename
	// Common patterns: "001.jpg", "page_01.jpg", "img-1.jpg", etc.
	var targetName string

	// Check if the name ends with a number
	numRegex := regexp.MustCompile(`(\d+)$`)
	if matches := numRegex.FindStringSubmatch(nameWithoutExt); len(matches) > 1 {
		// Found a number at the end
		numStr := matches[1]
		numLen := len(numStr)

		// Only use this pattern if the number is reasonable (2-4 digits)
		// This filters out random IDs like "HFAZWmjX0AAiPcs" where "cs" is not a page number
		if numLen >= 2 && numLen <= 4 {
			prefix := nameWithoutExt[:len(nameWithoutExt)-numLen]
			targetName = fmt.Sprintf("%s%0*d%s", prefix, numLen, targetIndex+1, ext)
		} else {
			// Number is too long or too short - probably not a page number
			return ""
		}
	} else {
		// No number found - can't calculate sequential path
		return ""
	}

	if dir == "." {
		return targetName
	}
	return filepath.Join(dir, targetName)
}

// encodePath properly encodes a path for use in URLs
func encodePath(path string) string {
	return strings.ReplaceAll(url.PathEscape(path), "%2F", "/")
}

// ============================================================
// Data Models
// ============================================================

type MediaFile struct {
	Path     string   `json:"path"`
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Mtime    int64    `json:"mtime"`
	Number   *int     `json:"number,omitempty"`
	Tags     []string `json:"tags"`
	Section  string   `json:"section,omitempty"`
	FileSize int64    `json:"file_size,omitempty"`
	FileHash string   `json:"file_hash,omitempty"`
}

type Series struct {
	Name      string    `json:"name"`
	UpdatedAt int64     `json:"updated_at,omitempty"`
	Chapters  []Chapter `json:"chapters"`
	Section   string    `json:"_section,omitempty"`
	CoverPath string    `json:"coverPath,omitempty"`
}

type Chapter struct {
	Name   string     `json:"name"`
	Images []ImageRef `json:"images"`
}

type ImageRef struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	Mtime int64  `json:"mtime,omitempty"`
}

type SeriesInfo struct {
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Author      string   `json:"author"`
	Status      string   `json:"status"`
	Genres      []string `json:"genres"`
	Source      string   `json:"source"`
	CoverURL    string   `json:"coverUrl"`
	CoverPath   string   `json:"coverPath"`
}

// rawSeriesInfo mirrors the first-version schema of series-info.json.
type rawSeriesInfo struct {
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Author      string   `json:"author"`
	Status      string   `json:"status"`
	Genres      []string `json:"genres"`
	CoverURL    string   `json:"coverUrl"`
	Source      string   `json:"source"`
}

// resolveSeriesCover returns a relative cover path or external URL for the
// series splash page. It prefers local files over external URLs to avoid CORS.
func resolveSeriesCover(seriesDir string, info rawSeriesInfo) string {
	coverExts := []string{".webp", ".jpg", ".jpeg", ".png"}
	for _, ext := range coverExts {
		candidate := filepath.Join(seriesDir, "cover"+ext)
		if _, err := os.Stat(candidate); err == nil {
			return "cover" + ext
		}
	}

	// Flat series fallback: first image file directly in the series directory.
	entries, _ := os.ReadDir(seriesDir)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if IsMediaFile(entry.Name()) {
			return entry.Name()
		}
	}

	if info.CoverURL != "" {
		return info.CoverURL
	}
	return ""
}

// readSeriesInfo loads series-info.json from the series directory and
// normalizes it into a SeriesInfo response. Missing fields become empty
// strings; the title falls back to the folder name.
func readSeriesInfo(seriesDir, seriesName string) SeriesInfo {
	info := SeriesInfo{Title: seriesName}

	data, err := os.ReadFile(filepath.Join(seriesDir, "series-info.json"))
	if err != nil {
		info.CoverPath = resolveSeriesCover(seriesDir, rawSeriesInfo{})
		return info
	}

	var raw rawSeriesInfo
	if err := json.Unmarshal(data, &raw); err != nil {
		info.CoverPath = resolveSeriesCover(seriesDir, raw)
		return info
	}

	if raw.Title != "" {
		info.Title = raw.Title
	}
	info.Description = raw.Description
	info.Author = raw.Author
	info.Status = raw.Status
	info.Source = raw.Source
	info.CoverURL = raw.CoverURL
	info.Genres = raw.Genres
	info.CoverPath = resolveSeriesCover(seriesDir, raw)
	return info
}

const IndexVersion = 3

type IndexFile struct {
	Version   int    `json:"version"`
	Section   string `json:"section"`
	RootDir   string `json:"root_dir"`
	ScannedAt string `json:"scanned_at"`
}

type IndexImagesFile struct {
	IndexFile
	Files []MediaFile `json:"files"`
}

type IndexMangaFile struct {
	IndexFile
	Series []Series `json:"series"`
}

// migrateTask tracks a section that needs v1â†’v2 hash migration.
// Migration is deferred to a background goroutine so the server can
// start accepting connections immediately instead of blocking for
// minutes while hashing thousands of files.
type migrateTask struct {
	section string
	dir     string
}

// pendingMigrations collects sections that need v1â†’v2 hash migration.
// Populated during index loading; consumed by runPendingMigrations
// after the HTTP server starts listening.
var pendingMigrations []migrateTask

func indexFilePath(cfg *Config, section string) string {
	dir := cfg.IndexPath
	if dir == "" {
		dir = "./index"
	}
	return filepath.Join(dir, "index-"+section+".json")
}

// archiveIndex moves the current index file for a section to an archive subdirectory
// with a timestamp suffix. This preserves the previous index in case the new scan
// produces unexpected results.
func archiveIndex(cfg *Config, section string) error {
	currentPath := indexFilePath(cfg, section)

	// Check if current index exists
	if _, err := os.Stat(currentPath); err != nil {
		if os.IsNotExist(err) {
			debugLog("[INDEX] No existing index to archive for %s", section)
			return nil
		}
		return fmt.Errorf("stat index %s: %w", section, err)
	}

	// Create archive directory
	dir := cfg.IndexPath
	if dir == "" {
		dir = "./index"
	}
	archiveDir := filepath.Join(dir, "archive")
	if err := os.MkdirAll(archiveDir, 0755); err != nil {
		return fmt.Errorf("create archive directory: %w", err)
	}

	// Move with timestamp suffix.
	// L16: the timestamp is second-granular, so two archives in the same
	// second (startup archive + an immediate manual reindex) produced the same
	// path and the second rename silently overwrote the first archive.
	timestamp := time.Now().Format("20060102-150405")
	archivePath := filepath.Join(archiveDir, "index-"+section+"-"+timestamp+".json")
	for n := 1; ; n++ {
		if _, err := os.Stat(archivePath); os.IsNotExist(err) {
			break
		}
		if n >= 1000 {
			return fmt.Errorf("could not find a free archive name for %s near %s", section, timestamp)
		}
		archivePath = filepath.Join(archiveDir, fmt.Sprintf("index-%s-%s-%d.json", section, timestamp, n))
	}

	if err := os.Rename(currentPath, archivePath); err != nil {
		// On some systems (e.g., cross-device), Rename may fail; fall back to copy+delete
		debugLog("[INDEX] Rename failed for archive (%v), falling back to copy", err)
		data, readErr := os.ReadFile(currentPath)
		if readErr != nil {
			return fmt.Errorf("read index for archive %s: %w", section, readErr)
		}
		if writeErr := os.WriteFile(archivePath, data, 0644); writeErr != nil {
			return fmt.Errorf("write archive index %s: %w", section, writeErr)
		}
		if delErr := os.Remove(currentPath); delErr != nil {
			log.Printf("[INDEX] Warning: could not remove original after archive copy: %v", delErr)
		}
	}

	log.Printf("[INDEX] Archived %s index to %s", section, archivePath)

	// Clean up old archives: keep only the 5 most recent per section
	cleanOldArchives(archiveDir, section, 5)

	return nil
}

// cleanOldArchives removes old archive files for a section, keeping only the
// most recent maxKeep files. Archives are sorted by modification time.
func cleanOldArchives(archiveDir, section string, maxKeep int) {
	prefix := "index-" + section + "-"
	entries, err := os.ReadDir(archiveDir)
	if err != nil {
		return
	}

	// Collect archive files for this section
	var archives []os.DirEntry
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), prefix) {
			archives = append(archives, entry)
		}
	}

	// If we have more than maxKeep, remove the oldest
	if len(archives) <= maxKeep {
		return
	}

	// Sort by name (timestamp-based names sort chronologically)
	sort.Slice(archives, func(i, j int) bool {
		return archives[i].Name() < archives[j].Name()
	})

	// Remove oldest files (all except the last maxKeep)
	for i := 0; i < len(archives)-maxKeep; i++ {
		oldPath := filepath.Join(archiveDir, archives[i].Name())
		if err := os.Remove(oldPath); err != nil {
			log.Printf("[INDEX] Warning: could not remove old archive %s: %v", oldPath, err)
		} else {
			log.Printf("[INDEX] Removed old archive: %s", oldPath)
		}
	}
}

func saveIndex(cfg *Config, section string, data interface{}) error {
	path := indexFilePath(cfg, section)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create index directory: %w", err)
	}

	jsonData, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("marshal index: %w", err)
	}

	// L1: unique scratch name — debounced index saves can run concurrently with
	// a scan-triggered save for the same section, and a shared ".tmp" name let
	// them stomp on each other between write and rename.
	tmpPath := cacheTempPath(path)
	if err := os.WriteFile(tmpPath, jsonData, 0644); err != nil {
		return fmt.Errorf("write temp index: %w", err)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("rename temp index: %w", err)
	}

	debugLog("[INDEX] Saved index for %s to %s (%d bytes)", section, path, len(jsonData))
	return nil
}

func loadIndex(cfg *Config, section string, data interface{}) error {
	path := indexFilePath(cfg, section)
	jsonData, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read index %s: %w", section, err)
	}

	if err := json.Unmarshal(jsonData, data); err != nil {
		return fmt.Errorf("unmarshal index %s: %w", section, err)
	}

	debugLog("[INDEX] Loaded index for %s from %s (%d bytes)", section, path, len(jsonData))
	return nil
}

func saveImagesIndex(cfg *Config, section, rootDir string, files []MediaFile) error {
	idx := IndexImagesFile{
		IndexFile: IndexFile{
			Version:   IndexVersion,
			Section:   section,
			RootDir:   rootDir,
			ScannedAt: time.Now().Format(time.RFC3339),
		},
		Files: files,
	}
	return saveIndex(cfg, section, idx)
}

func saveMangaIndex(cfg *Config, section, rootDir string, series []Series) error {
	idx := IndexMangaFile{
		IndexFile: IndexFile{
			Version:   IndexVersion,
			Section:   section,
			RootDir:   rootDir,
			ScannedAt: time.Now().Format(time.RFC3339),
		},
		Series: series,
	}
	return saveIndex(cfg, section, idx)
}

func loadImagesIndex(cfg *Config, section string) (*IndexImagesFile, error) {
	var idx IndexImagesFile
	if err := loadIndex(cfg, section, &idx); err != nil {
		return nil, err
	}
	if idx.Version != IndexVersion && idx.Version != 1 && idx.Version != 2 {
		return nil, fmt.Errorf("index version mismatch: got %d, want %d", idx.Version, IndexVersion)
	}
	if idx.Version == 2 {
		log.Printf("[INDEX] Loading v2 index for %s â€” will upgrade to v%d on next save", section, IndexVersion)
	}
	if idx.Section != section {
		return nil, fmt.Errorf("index section mismatch: got %s, want %s", idx.Section, section)
	}
	return &idx, nil
}

func loadMangaIndex(cfg *Config, section string) (*IndexMangaFile, error) {
	var idx IndexMangaFile
	if err := loadIndex(cfg, section, &idx); err != nil {
		return nil, err
	}
	if idx.Version != IndexVersion && idx.Version != 1 && idx.Version != 2 {
		return nil, fmt.Errorf("index version mismatch: got %d, want %d", idx.Version, IndexVersion)
	}
	if idx.Version == 2 {
		log.Printf("[INDEX] Loading v2 index for %s â€” will upgrade to v%d on next save", section, IndexVersion)
	}
	if idx.Section != section {
		return nil, fmt.Errorf("index section mismatch: got %s, want %s", idx.Section, section)
	}
	return &idx, nil
}

func loadIndexIntoDB(cfg *Config, db *InMemoryDB, section string) (bool, error) {
	dir := cfg.Directories[section]
	if dir == "" {
		return false, fmt.Errorf("no directory configured for section %s", section)
	}

	switch section {
	case SectionImages:
		idx, err := loadImagesIndex(cfg, section)
		if err != nil {
			return false, err
		}
		if idx.RootDir != dir {
			return false, fmt.Errorf("index root dir mismatch: index has %s, config has %s", idx.RootDir, dir)
		}
		for i := range idx.Files {
			idx.Files[i].Section = section
		}
		// Bulk-apply the parsed index in chunks. The old file-by-file
		// db.SaveFile took one full write-lock (+ rev bump) per entry: on a
		// 100k-file index that is 100k writer-preferring lock handoffs right
		// when the server first comes up, starving every reader for the
		// duration. Chunks of 5000 keep each acquisition brief so startup
		// readers keep serving.
		const indexLoadChunk = 5000
		for start := 0; start < len(idx.Files); start += indexLoadChunk {
			end := start + indexLoadChunk
			if end > len(idx.Files) {
				end = len(idx.Files)
			}
			db.SaveFiles(idx.Files[start:end])
		}
		// Migrate v1 indices in the background so the server can start
		// listening immediately. Computing SHA-256 hashes for thousands of
		// files on a network drive can take minutes â€” blocking startup
		// prevents any connections during that entire time.
		if idx.Version == 1 {
			pendingMigrations = append(pendingMigrations, migrateTask{section: section, dir: dir})
			log.Printf("[MIGRATE] Section %q has v1 index â€” migration will run in background", section)
		}
		return true, nil

	case SectionManga, SectionHManga:
		idx, err := loadMangaIndex(cfg, section)
		if err != nil {
			return false, err
		}
		if idx.RootDir != dir {
			return false, fmt.Errorf("index root dir mismatch: index has %s, config has %s", idx.RootDir, dir)
		}
		db.SaveMangaFolders(section, idx.Series)
		return true, nil
	}

	return false, fmt.Errorf("unknown section: %s", section)
}

func verifySection(cfg *Config, db *InMemoryDB, section string) {
	dir := cfg.Directories[section]
	if dir == "" {
		return
	}

	if !db.TrySetScanning(section) {
		log.Printf("[VERIFY] Skipping %s â€” scan already in progress", section)
		return
	}
	defer db.SetScanning(section, false)

	log.Printf("[VERIFY] Starting verification for %s", section)
	start := time.Now()

	var changed bool
	switch section {
	case SectionImages:
		changed = verifyImagesSection(cfg, db, section, dir)
	case SectionManga:
		changed = verifyMangaSection(cfg, db, section, dir)
	case SectionHManga:
		changed = verifyMangaSection(cfg, db, section, dir)
	}

	if changed {
		if err := saveSectionIndex(cfg, db, section); err != nil {
			log.Printf("[VERIFY] Failed to save index for %s: %v", section, err)
		}
	} else {
		log.Printf("[VERIFY] No changes for %s â€” skipping index save", section)
	}
	log.Printf("[VERIFY] Completed %s in %v", section, time.Since(start))
}

func verifyImagesSection(cfg *Config, db *InMemoryDB, section, dir string) bool {
	// Snapshot of current file paths in the DB. This is intentionally taken once
	// under RLock. Files deleted during the loop below are still present in this
	// snapshot, but that's harmless â€” they won't exist on disk so they won't be
	// re-added by the filepath.Walk pass. Modified/added files written via SaveFile
	// are safe because SaveFile acquires its own lock.
	// Snapshot the section files ONCE under a single RLock. The previous
	// pattern (re-lookup of each file taking RLock twice per path) meant Go's
	// write-preferring RWMutex could block every /api/files reader for the
	// entire verify pass whenever a writer queued up - minutes on a network
	// volume. With one acquisition, readers keep serving the pre-verify set
	// (stale but coherent) throughout the walk and only pause for the brief
	// apply splice at the very end.
	db.mu.RLock()
	snapshot := make(map[string]MediaFile)
	existingPaths := make(map[string]bool)
	var orphanPaths []string // in filesBySection but missing from files (defensive)
	if paths, ok := db.filesBySection[section]; ok {
		snapshot = make(map[string]MediaFile, len(paths))
		existingPaths = make(map[string]bool, len(paths))
		for p := range paths {
			existingPaths[p] = true
			if f, ok := db.files[p]; ok {
				snapshot[p] = f
			} else {
				orphanPaths = append(orphanPaths, p)
			}
		}
	}
	db.mu.RUnlock()

	var modified int
	var modifiedFiles []MediaFile

	// For rename detection: when a file is missing from disk, we need its
	// stored FileHash + parent directory to match it against a newly-detected
	// file at a different path. Without this, a rename is treated as a
	// delete + add pair, which loses tag associations, notification state,
	// and forces a thumbnail cache regeneration (the cache is keyed by
	// sha256 of the relative path).
	type removedCandidate struct {
		relPath   string
		file      MediaFile
		parentDir string // relative parent directory ("foo/bar")
		fullSize  int64
	}
	var removed []removedCandidate

	// checkModified updates the batched-modify list when a file's mtime
	// differs from the DB record. Used for both files seen in the walk and
	// (fallback) files the walk never visited.
	checkModified := func(f MediaFile, relPath, fullPath string, info os.FileInfo) {
		if f.Mtime == info.ModTime().Unix() {
			return
		}
		pathTags := pathTagsFromDir(relPath)
		folder := filepath.Base(filepath.Dir(fullPath))
		num, tags := ParseFilename(info.Name(), folder)
		tags = append(pathTags, tags...)
		if f.Type == "video" {
			tags = FilterTags([]string{folder})
		}
		// L11: hashing can fail transiently (file locked by an in-progress
		// download, network drive hiccup). Blanking FileHash on the way
		// through would permanently break rename detection and dedup
		// bookkeeping for a file that is otherwise fine, so skip the whole
		// update — including Mtime — and let the next verify pass retry.
		newHash := computeFileHash(fullPath)
		if newHash == "" {
			log.Printf("[VERIFY] Warning: could not hash %s, keeping previous record this pass", relPath)
			return
		}
		f.Mtime = info.ModTime().Unix()
		f.FileSize = info.Size()
		f.Number = num
		f.Tags = dedupeTags(tags)
		f.FileHash = newHash
		// Batch the write into the final apply splice below instead of
		// SaveFile per modified file (each acquisition would re-open the
		// reader-starvation window).
		modifiedFiles = append(modifiedFiles, f)
		modified++
	}

	// SINGLE traversal. filepath.Walk hands us disk FileInfo for every
	// media file under the root in one pass — both the ones the DB knows
	// (mtime compare) and the ones it doesn't (added candidates). The old
	// code additionally did os.Stat for every indexed file (a second full
	// library's worth of metadata round-trips, ~2x the IO per 10-min tick,
	// worst on SMB where each stat is a network op).
	//
	// Snapshot entries the walk never visited are still individually
	// stat-checked afterwards, so a timed-out walk, an unreadable
	// subdirectory, or a file that appeared after the walk passed cannot
	// masquerade as a delete — removal semantics stay exactly "stat says
	// IsNotExist", same as before.
	ctx, cancel := context.WithTimeout(context.Background(), scanTimeoutDuration())
	defer cancel()
	type addedCandidate struct {
		rel       string
		fullPath  string
		info      os.FileInfo
		fileHash  string
		parentDir string
	}
	var added []addedCandidate
	seen := make(map[string]bool, len(snapshot))
	walkErr := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if err != nil || info.IsDir() || !IsMediaFile(info.Name()) {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			log.Printf("[VERIFY] Cannot compute relative path for %s: %v", path, err)
			return nil
		}
		rel = filepath.ToSlash(rel)
		if existingPaths[rel] {
			seen[rel] = true
			if f, ok := snapshot[rel]; ok {
				checkModified(f, rel, path, info)
			}
			return nil
		}
		added = append(added, addedCandidate{
			rel:       rel,
			fullPath:  path,
			info:      info,
			parentDir: filepath.ToSlash(filepath.Dir(rel)),
		})
		return nil
	})
	if walkErr != nil {
		log.Printf("[VERIFY] Error walking directory %s: %v", dir, walkErr)
	}

	// Anything in the snapshot the walk did not visit: deleted, hidden
	// under an unreadable/unreached subtree, or missed because the walk
	// timed out. Confirm with a direct stat (the common case — everything
	// present and unchanged — costs zero extra stats here) and apply the
	// same mtime-diff handling the walk would have.
	for relPath, f := range snapshot {
		if seen[relPath] {
			continue
		}
		fullPath := filepath.Join(dir, relPath)
		info, err := os.Stat(fullPath)
		if err != nil {
			if os.IsNotExist(err) {
				removed = append(removed, removedCandidate{
					relPath:   relPath,
					file:      f,
					parentDir: filepath.ToSlash(filepath.Dir(relPath)),
					fullSize:  f.FileSize,
				})
			}
			continue
		}
		checkModified(f, relPath, fullPath, info)
	}

	// filesBySection entries with no matching db.files entry still need to be
	// dropped from filesBySection so they don't linger.
	for _, p := range orphanPaths {
		removed = append(removed, removedCandidate{relPath: p})
	}

	// Compute hashes for added files so we can match renames. Hashes are
	// already computed by SaveFile for brand-new files; doing it here too is
	// a duplicate cost on the non-rename path but keeps the match logic
	// straightforward and avoids a second walk.
	for i := range added {
		added[i].fileHash = computeFileHash(added[i].fullPath)
	}

	// Match renames: for each added file, look for a removed file in the
	// same parent directory with the same content hash AND size. Match 1:1
	// (a removed entry is consumed by the first added file that matches it)
	// so two files with identical content in the same directory still each
	// get a clean delete+add â€” the second add won't false-match the first's
	// consumed removed slot.
	renamed := 0
	consumedRemoved := make(map[int]bool)
	consumedAdded := make(map[int]bool)
	// renamePairs maps removed index -> added index so the apply phase can
	// look up the new path/name without re-matching.
	renamePairs := make(map[int]int)
	for ai, a := range added {
		for ri, r := range removed {
			if consumedRemoved[ri] {
				continue
			}
			if r.file.FileHash == "" || r.file.FileHash != a.fileHash {
				continue
			}
			if r.fullSize != a.info.Size() {
				continue
			}
			if r.parentDir != a.parentDir {
				continue
			}
			consumedRemoved[ri] = true
			consumedAdded[ai] = true
			renamePairs[ri] = ai
			renamed++
			break
		}
	}

	// M14: a disconnected/unmounted network share (or an expired SMB session)
	// makes every stat fail with IsNotExist, which would otherwise empty the
	// live section while the walk finds nothing to re-add. Emptying a gallery
	// index is the expensive, user-visible mistake, and "over half the library
	// vanished and nothing new was found" is much more likely to be a mount
	// fault than a delete storm — but only when the library root itself is
	// unreadable or the walk failed. On a healthy filesystem a genuine mass
	// delete walks fine and is applied normally.
	rootStatErr := error(nil)
	if _, err := os.Stat(dir); err != nil {
		rootStatErr = err
	}
	liveRemovals := 0
	for ri := range removed {
		if !consumedRemoved[ri] {
			liveRemovals++
		}
	}
	skipRemovals := len(snapshot) > 0 && liveRemovals > len(snapshot)/2 && len(added) == 0 &&
		(walkErr != nil || rootStatErr != nil)
	if skipRemovals {
		log.Printf("[VERIFY] SKIPPING %d removal(s) in %s: %d of %d indexed files appear gone, nothing new was found under %s, and the library itself is not fully readable (root=%v walk=%v). Treating as a disconnected library rather than a delete storm; the index is left untouched.",
			liveRemovals, section, liveRemovals, len(snapshot), dir, rootStatErr, walkErr)
	}

	// Apply all changes atomically under one lock so the tag/hash/file maps
	// are consistent at every point a concurrent reader can observe them.
	trulyRemoved := 0
	trulyAdded := 0
	db.mu.Lock()
	for ri, r := range removed {
		if consumedRemoved[ri] {
			// Rename: update the existing entry's Path/Name in place. The
			// DB key changes from old relPath to new relPath; secondary
			// indexes are remapped. FileHash is preserved (the match
			// precondition proved the content is unchanged).
			ai, ok := renamePairs[ri]
			if !ok {
				// Shouldn't happen â€” consumedRemoved[ri] was only set when
				// we matched an added entry. Fall back to treating as removed.
				consumedRemoved[ri] = false
				continue
			}
			a := added[ai]

			oldEntry := r.file
			newEntry := oldEntry
			newEntry.Path = a.rel
			newEntry.Name = a.info.Name()
			newEntry.Mtime = a.info.ModTime().Unix()
			newEntry.FileSize = a.info.Size()
			// Recompute path-derived fields for the new location. Tags from
			// the filename/folder may differ from the old location; the
			// simplest correct behavior is to rebuild them from the new
			// path the same way a fresh insert would.
			newPathTags := pathTagsFromDir(a.rel)
			newFolder := filepath.Base(filepath.Dir(a.rel))
			newNum, newTags := ParseFilename(a.info.Name(), newFolder)
			newTags = append(newPathTags, newTags...)
			if newEntry.Type == "video" {
				newTags = FilterTags([]string{newFolder})
			}
			newEntry.Number = newNum
			newEntry.Tags = dedupeTags(newTags)

			// Remap the secondary indexes: remove old keys, insert new.
			//
			// We intentionally bypass db.saveFileLocked here. That helper
			// inserts at f.Path unconditionally and treats it as either a
			// new insert or an in-place update of the SAME path â€” neither
			// works for a rename where the key moves from oldEntry.Path to
			// a.rel. The match precondition (same FileHash + size + parent
			// dir) guarantees oldEntry still owns the hash mapping if one
			// exists, so the hash-index remap below is safe.
			db.removeFileTagAssociations(oldEntry.Path, oldEntry.Tags)
			db.files[a.rel] = newEntry
			delete(db.files, oldEntry.Path)
			if db.filesBySection[section] != nil {
				delete(db.filesBySection[section], oldEntry.Path)
				db.filesBySection[section][a.rel] = true
			}
			// Hash indexes: the hash is unchanged (rename-detection precondition),
			// but hashToPath's value points at the old path â€” update it.
			if newEntry.FileHash != "" {
				if htp, ok := db.hashToPath[section]; ok {
					if htp[newEntry.FileHash] == oldEntry.Path {
						htp[newEntry.FileHash] = a.rel
					}
				}
			}
			// Re-associate tags at the new path so tag stats follow the file.
			db.addFileTagAssociations(a.rel, newEntry.Tags)
			continue
		}
		// Truly removed â€” delete as before.
		if skipRemovals {
			// M14: see the guard above — do not apply mass removals while the
			// library itself is unreadable.
			continue
		}
		if oldEntry, ok := db.files[r.relPath]; ok {
			db.removeFileTagAssociations(r.relPath, oldEntry.Tags)
			if oldEntry.FileHash != "" {
				// Only delete the shared hash from hashesBySection / hashToPath
				// when THIS file actually owns the hash mapping. After the
				// dedup fix, a colliding duplicate file (same content hash as
				// another file in the section) is indexed in db.files but is
				// NOT registered in the hash index (hashCollision skips it).
				// Unconditionally deleting hashesBySection[hash] here would wipe
				// the original owner's hash entry, corrupting the index. The
				// htp[f.FileHash] == relPath check confirms ownership.
				if htp, ok := db.hashToPath[section]; ok && htp[oldEntry.FileHash] == r.relPath {
					if hashes, ok := db.hashesBySection[section]; ok {
						delete(hashes, oldEntry.FileHash)
					}
					delete(htp, oldEntry.FileHash)
				}
			}
			delete(db.files, r.relPath)
			delete(db.filesBySection[section], r.relPath)
			trulyRemoved++
		}
	}

	// Insert truly-new files (those that weren't matched as renames).
	for ai, a := range added {
		if consumedAdded[ai] {
			continue
		}
		pathTags := pathTagsFromDir(a.rel)
		folder := filepath.Base(filepath.Dir(a.rel))
		num, tags := ParseFilename(a.info.Name(), folder)
		tags = append(pathTags, tags...)
		fileType := "image"
		if isVideoFile(a.info.Name()) {
			fileType = "video"
			tags = FilterTags([]string{folder})
		}
		file := MediaFile{
			Path:     a.rel,
			Name:     a.info.Name(),
			Type:     fileType,
			Mtime:    a.info.ModTime().Unix(),
			Number:   num,
			Tags:     dedupeTags(tags),
			Section:  section,
			FileSize: a.info.Size(),
			FileHash: a.fileHash,
		}
		db.saveFileLocked(file)
		trulyAdded++
	}

	// Modified files land in the same brief write-lock acquisition as the
	// rename/remove/add splice, so the entire verify outcome becomes visible
	// atomically and readers only stall for this one splice.
	for _, mf := range modifiedFiles {
		db.saveFileLocked(mf)
	}
	db.rev.Add(1)
	db.mu.Unlock()

	totalChanges := trulyRemoved + renamed + modified + trulyAdded
	if totalChanges > 0 {
		log.Printf("[VERIFY] %s changes: %d renamed, %d removed, %d modified, %d added", section, renamed, trulyRemoved, modified, trulyAdded)
	} else {
		log.Printf("[VERIFY] %s: no changes detected", section)
	}
	return totalChanges > 0
}

func verifyMangaSection(cfg *Config, db *InMemoryDB, section, dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		log.Printf("[VERIFY] Cannot read directory %s: %v", dir, err)
		return false
	}

	var prevMangaState map[string][]string
	var prevArchiveState map[string][]string
	// Gate notifications on either notifier being configured. The original
	// code only checked Gotify, which silently broke Discord-only setups
	// (the chapter path also has this pre-existing bug â€” fixed here too).
	gn := getGotifyNotifier()
	dn := getDiscordNotifier()
	notifiersActive := gn != nil || dn != nil
	if notifiersActive {
		if section == SectionHManga {
			// h-manga notifies on archive additions, not new chapter
			// subdirectories. Unlike chapters (DB-derived), archives are
			// disk-derived â€” a new .cbz in an existing artist dir does NOT
			// trigger needsRescan (the artist dir already exists and no
			// subdirs changed). So we must take this snapshot here even
			// when no rescan is needed; gating on needsRescan would silently
			// skip archive detection on the periodic timer.
			prevArchiveState = getHMangaArchiveSnapshot(dir)
		} else {
			prevMangaState = getMangaChapterSnapshot(db, section)
		}
	}

	db.mu.RLock()
	existingSeries := make(map[string]bool)
	currentFolders, hasFolders := db.mangaFolders[section]
	if hasFolders {
		for _, s := range currentFolders {
			existingSeries[s.Name] = true
		}
	}
	db.mu.RUnlock()

	needsRescan := false

	// Check 1: New directories on disk that aren't in the DB
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if !existingSeries[entry.Name()] {
			needsRescan = true
			break
		}
	}

	// Check 2: Directories in the DB that no longer exist on disk
	if !needsRescan {
		for _, s := range currentFolders {
			if _, err := os.Stat(filepath.Join(dir, s.Name)); os.IsNotExist(err) {
				needsRescan = true
				break
			}
		}
	}

	// Check 3: Chapter-level changes within existing series.
	// When a chapter directory is renamed, the series directory still exists
	// but its chapter list no longer matches. We build a quick lookup of
	// what chapters the DB expects for each series and verify they exist on disk.
	if !needsRescan {
		// Build a map from series name -> set of chapter names for quick lookup.
		// Skip "Root" chapter names since they are virtual â€” they represent
		// root-level images in the series directory, not actual subdirectories.
		seriesChapters := make(map[string]map[string]bool)
		for _, s := range currentFolders {
			chSet := make(map[string]bool, len(s.Chapters))
			for _, ch := range s.Chapters {
				if ch.Name != "Root" {
					chSet[ch.Name] = true
				}
			}
			seriesChapters[s.Name] = chSet
		}

		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			chSet, ok := seriesChapters[entry.Name()]
			if !ok {
				// Already detected as new directory above
				continue
			}

			seriesPath := filepath.Join(dir, entry.Name())
			subEntries, err := os.ReadDir(seriesPath)
			if err != nil {
				// Can't read directory â€” might be a permission issue, trigger rescan
				needsRescan = true
				break
			}

			// Check if this series has sub-directories (chapters)
			hasSubDirs := false
			for _, sub := range subEntries {
				if sub.IsDir() {
					hasSubDirs = true
					break
				}
			}

			if hasSubDirs {
				// Build set of on-disk chapter directory names
				onDiskChapters := make(map[string]bool)
				for _, sub := range subEntries {
					if sub.IsDir() {
						onDiskChapters[sub.Name()] = true
					}
				}

				// Check: every chapter in the DB must exist on disk.
				// (Virtual "Root" chapters were already excluded from chSet.)
				for chName := range chSet {
					if !onDiskChapters[chName] {
						needsRescan = true
						break
					}
				}
				if needsRescan {
					break
				}

				// Check: every chapter directory on disk must be in the DB
				for diskChName := range onDiskChapters {
					if !chSet[diskChName] {
						needsRescan = true
						break
					}
				}
				if needsRescan {
					break
				}
			} else {
				// Series with no sub-directories (flat structure).
				// Check that the file list in the DB still matches.
				// For flat series, there's typically a single "Root" or self-named chapter.
				// Verify that media files on disk match what's in the DB.
				// Find the chapter entry for this series to compare files.
				var seriesObj *Series
				for i := range currentFolders {
					if currentFolders[i].Name == entry.Name() {
						seriesObj = &currentFolders[i]
						break
					}
				}
				// L9: the old guard was `seriesObj != nil &&
				// len(seriesObj.Chapters) > 0`, so a series the DB knows about
				// but lists with NO chapters (scan interrupted mid-series, or
				// images dropped into a chapter-less folder later) was skipped
				// entirely and its new files were never discovered. An empty
				// dbFiles set below already means "the DB expects nothing", so
				// any media file on disk correctly triggers a rescan.
				if seriesObj != nil {
					// Build set of on-disk media file names
					onDiskFiles := make(map[string]bool)
					for _, sub := range subEntries {
						if !sub.IsDir() && IsMediaFile(sub.Name()) {
							onDiskFiles[sub.Name()] = true
						}
					}
					// Build set of DB file names
					dbFiles := make(map[string]bool)
					for _, ch := range seriesObj.Chapters {
						for _, img := range ch.Images {
							dbFiles[img.Name] = true
						}
					}
					// Check for mismatches
					for dbName := range dbFiles {
						if !onDiskFiles[dbName] {
							needsRescan = true
							break
						}
					}
					if !needsRescan {
						for diskName := range onDiskFiles {
							if !dbFiles[diskName] {
								needsRescan = true
								break
							}
						}
					}
					if needsRescan {
						break
					}
				}
			}
		}
	}

	if needsRescan || !hasFolders {
		var folders []Series
		if section == SectionManga {
			folders = ScanMangaStructure(dir)
		} else {
			folders = ScanHMangaStructure(dir)
		}
		db.SaveMangaFolders(section, folders)
		log.Printf("[VERIFY] %s: rescanned (%d series)", section, len(folders))

		if notifiersActive {
			if section == SectionHManga && prevArchiveState != nil {
				currentArchiveState := getHMangaArchiveSnapshot(dir)
				newArchives := diffHMangaArchives(prevArchiveState, currentArchiveState)
				notifyNewArchives(newArchives, section, gn, dn)
			} else if prevMangaState != nil {
				newChapters := diffMangaChapters(prevMangaState, folders, section)
				if len(newChapters) > 0 {
					grouped := make(map[string][]string)
					for _, nc := range newChapters {
						grouped[nc.Series] = append(grouped[nc.Series], nc.Chapter)
					}
					for series, chapters := range grouped {
						if gn != nil {
							gn.NotifyBatch(series, section, chapters)
						}
						if dn != nil {
							dn.NotifyBatch(series, section, chapters)
						}
					}
				}
			}
		}
		return true
	} else {
		log.Printf("[VERIFY] %s: no changes detected", section)
		// For h-manga, archives are disk-derived and a new .cbz in an
		// existing artist dir does NOT trigger needsRescan (the artist dir
		// already exists and no subdirs changed). So we still diff the
		// archive snapshot here even when no DB rescan was needed â€” this is
		// the periodic-timer path for archive detection.
		if notifiersActive && section == SectionHManga && prevArchiveState != nil {
			currentArchiveState := getHMangaArchiveSnapshot(dir)
			newArchives := diffHMangaArchives(prevArchiveState, currentArchiveState)
			notifyNewArchives(newArchives, section, gn, dn)
		}
		return false
	}
}

func saveSectionIndex(cfg *Config, db *InMemoryDB, section string) error {
	dir := cfg.Directories[section]
	if dir == "" {
		return nil
	}

	switch section {
	case SectionImages:
		files := db.GetFilesBySection(section)
		// If scanning produced no files, retain the old index rather than
		// writing an empty one. This protects against transient issues like
		// a network drive being temporarily unavailable.
		if len(files) == 0 {
			oldPath := indexFilePath(cfg, section)
			if _, err := os.Stat(oldPath); err == nil {
				log.Printf("[INDEX] No files found for %s â€” retaining existing index", section)
				return nil
			}
			log.Printf("[INDEX] No files found for %s and no existing index â€” writing empty index", section)
		}
		// Archive the old index before writing the new one
		if err := archiveIndex(cfg, section); err != nil {
			log.Printf("[INDEX] Warning: failed to archive old index for %s: %v", section, err)
		}
		return saveImagesIndex(cfg, section, dir, files)
	case SectionManga, SectionHManga:
		folders := db.GetMangaFolders(section)
		// If scanning produced no series, retain the old index rather than
		// writing an empty one. This protects against transient issues.
		if len(folders) == 0 {
			oldPath := indexFilePath(cfg, section)
			if _, err := os.Stat(oldPath); err == nil {
				log.Printf("[INDEX] No series found for %s â€” retaining existing index", section)
				return nil
			}
			log.Printf("[INDEX] No series found for %s and no existing index â€” writing empty index", section)
		}
		// Archive the old index before writing the new one
		if err := archiveIndex(cfg, section); err != nil {
			log.Printf("[INDEX] Warning: failed to archive old index for %s: %v", section, err)
		}
		return saveMangaIndex(cfg, section, dir, folders)
	}
	return nil
}

type indexSaveState struct {
	mu     sync.Mutex
	timers map[string]*time.Timer
}

var indexSaver indexSaveState

func initDebouncedSaveIndex() {
	indexSaver = indexSaveState{
		timers: make(map[string]*time.Timer),
	}
}

func debouncedSaveIndex(cfg *Config, db *InMemoryDB, section string) {
	indexSaver.mu.Lock()
	defer indexSaver.mu.Unlock()

	if t, ok := indexSaver.timers[section]; ok {
		t.Stop()
	}

	indexSaver.timers[section] = time.AfterFunc(5*time.Second, func() {
		indexSaver.mu.Lock()
		delete(indexSaver.timers, section)
		indexSaver.mu.Unlock()

		if err := saveSectionIndex(cfg, db, section); err != nil {
			log.Printf("[INDEX] Debounced save failed for %s: %v", section, err)
		}
	})
}

// flushPendingIndexSaves cancels all pending debounced index-save timers and
// synchronously writes the current index for every section that had a pending
// save. This is used on forced-shutdown paths (e.g. Windows CTRL_CLOSE_EVENT,
// where the OS hard-kills the process ~5s after the handler returns) to ensure
// in-memory index state is persisted before the process can be terminated,
// rather than relying on a background triggerShutdown that may not beat the
// OS deadline. Safe to call concurrently with debouncedSaveIndex.
func flushPendingIndexSaves(cfg *Config, db *InMemoryDB) {
	indexSaver.mu.Lock()
	pending := make([]string, 0, len(indexSaver.timers))
	for section, t := range indexSaver.timers {
		t.Stop()
		pending = append(pending, section)
	}
	indexSaver.timers = make(map[string]*time.Timer)
	indexSaver.mu.Unlock()

	for _, section := range pending {
		if err := saveSectionIndex(cfg, db, section); err != nil {
			log.Printf("[INDEX] Flush save failed for %s: %v", section, err)
		} else {
			log.Printf("[INDEX] Flushed pending save for %s", section)
		}
	}
}

func dedupeTags(tags []string) []string {
	if len(tags) <= 1 {
		return tags
	}
	seen := make(map[string]bool, len(tags))
	result := make([]string, 0, len(tags))
	for _, tag := range tags {
		if !seen[tag] {
			seen[tag] = true
			result = append(result, tag)
		}
	}
	return result
}

func computeFileHash(fullPath string) string {
	f, err := os.Open(fullPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func pathTagsFromDir(relPath string) []string {
	relDir := filepath.Dir(relPath)
	var pathTags []string
	if relDir != "." {
		parts := strings.Split(filepath.ToSlash(relDir), "/")
		for _, part := range parts {
			if part == "" {
				continue
			}
			normalized := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(part, " ", "_"), "-", "_"))
			if normalized != "" {
				pathTags = append(pathTags, normalized)
			}
		}
	}
	return pathTags
}

func migrateFileHashes(db *InMemoryDB, section, dir string) {
	files := db.GetFilesBySection(section)
	migrated := 0
	for _, f := range files {
		if f.FileHash != "" {
			continue
		}
		fullPath := filepath.Join(dir, f.Path)
		hash := computeFileHash(fullPath)
		if hash == "" {
			log.Printf("[MIGRATE] Warning: could not compute hash for %s", f.Path)
			continue
		}
		f.FileHash = hash
		db.SaveFile(f)
		migrated++
	}
	if migrated > 0 {
		log.Printf("[MIGRATE] Computed file hashes for %d files in section %q (v1 index migration)", migrated, section)
	}
}

// ============================================================
// In-Memory Database
// ============================================================

type InMemoryDB struct {
	files           map[string]MediaFile
	filesBySection  map[string]map[string]bool   // section -> set of file paths
	hashesBySection map[string]map[string]bool   // section -> set of file content hashes for dedup
	hashToPath      map[string]map[string]string // section -> hash -> file path (reverse index)
	tags            map[string][]string
	mangaFolders    map[string][]Series // section -> series list
	mu              sync.RWMutex
	scanning        map[string]bool
	scanningMu      sync.RWMutex
	// lastReindex[section] records the most recently completed reindex result
	// for that section. The entry from a prior run remains visible while a
	// new run is in flight â€” a polling client uses IsScanning to detect
	// "still running" and overwrites its view when the goroutine writes
	// the new result on completion.
	lastReindex   map[string]reindexResult
	lastReindexMu sync.RWMutex
	// rev counts DB mutations (insert/update/delete). The paginated gallery
	// endpoint uses it to build cheap ETags: unchanged data means same ETag,
	// so revalidating an unchanged page costs a 304 without any caching layer
	// that could serve stale pages forever.
	rev atomic.Uint64

	// sortedQueryCache memoizes the FULL sorted file list per
	// (section, sortMode), keyed on rev. Gallery pagination, ETag
	// revalidation after a scan's rev bump, and plain re-opens all re-query
	// the same (section, sort) combination, and every request used to copy
	// the whole section and O(n log n)-sort it under the RLock. Entries are
	// treated as read-only; QueryFiles hands callers private copies.
	sortedQueryMu    sync.Mutex
	sortedQueryCache map[string]sortedQueryBatch

	// tagStatsCache memoizes per-section GetTagStats by rev — the tag bar
	// hits /tags/stats and /tags/autocomplete on every keystroke.
	tagStatsMu    sync.Mutex
	tagStatsCache map[string]tagStatsBatch

	// pathCollisions records paths already warned about (M12), so a repeated
	// scan of a library that genuinely has the same relative path in two
	// sections logs the problem once instead of once per file per scan.
	// Guarded by mu.
	pathCollisions map[string]bool
}

// reindexResult is the cached outcome of the most recent reindex pass for a
// section. Persisted on the DB so that even after the originating HTTP
// handler returns (and the client disconnects), a later polling request can
// still observe the result. See /api/reindex/:section and /api/reindex/status.
type reindexResult struct {
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
	Changed     bool      `json:"changed"`
	Count       int       `json:"count"`
	Error       string    `json:"error,omitempty"`
}

func NewInMemoryDB() *InMemoryDB {
	return &InMemoryDB{
		files:           make(map[string]MediaFile),
		filesBySection:  make(map[string]map[string]bool),
		hashesBySection: make(map[string]map[string]bool),
		hashToPath:      make(map[string]map[string]string),
		tags:            make(map[string][]string),
		mangaFolders:    make(map[string][]Series),
		scanning:        make(map[string]bool),
		lastReindex:     make(map[string]reindexResult),
		pathCollisions:  make(map[string]bool),
		sortedQueryCache: make(map[string]sortedQueryBatch),
		tagStatsCache:    make(map[string]tagStatsBatch),
	}
}

// sortedQueryBatch is a rev-versioned memo of the full sorted file list for
// one (section, sortMode) key. Files are shared; never mutate in place.
type sortedQueryBatch struct {
	rev   uint64
	files []MediaFile
}

// tagStatsBatch is a rev-versioned memo of one section's tag stats.
type tagStatsBatch struct {
	rev   uint64
	stats []TagStat
}

func (db *InMemoryDB) SaveFile(f MediaFile) {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.saveFileLocked(f)
}

// saveFileLocked is the single source of truth for inserting/updating a
// MediaFile and maintaining every derived index (filesBySection, the tag
// reverse index db.tags, and the content-hash indexes hashesBySection /
// hashToPath). Caller MUST hold db.mu (the write lock).
//
// Factored out of SaveFile so bulk callers (SaveFiles, scan paths) can apply
// many files under a single write-lock acquisition instead of taking and
// releasing the lock per file. Go's sync.RWMutex is write-preferring, so a
// scan that calls SaveFile in a tight loop starves concurrent readers (the
// /api/files, /api/folders, /api/tags/stats endpoints all read under
// RLock); batching the writes collapses the reader-starvation window from
// "the entire scan" to a single brief splice at the end.
func (db *InMemoryDB) saveFileLocked(f MediaFile) {
	f.Tags = dedupeTags(f.Tags)

	if db.hashesBySection[f.Section] == nil {
		db.hashesBySection[f.Section] = make(map[string]bool)
	}

	hash := f.FileHash

	if _, pathExists := db.files[f.Path]; !pathExists {
		// New file. We intentionally do NOT skip files whose content hash
		// matches an existing entry: a media gallery legitimately contains
		// the same image in multiple folders (cross-posted art, imagesets,
		// copied files, renamed/moved files). Suppressing the new path here
		// leaves real files on disk unindexed and unservable. The hash index
		// (hashesBySection / hashToPath) is kept only for deletion
		// bookkeeping â€” see the collision handling below for updates.
		if hash != "" && db.hashesBySection[f.Section][hash] {
			debugLog("[DEDUP] Indexing duplicate-content file %q in section %q (hash %s already owned by %q)", f.Path, f.Section, hash, db.hashToPath[f.Section][hash])
		}
	}
	// Existing file update: clean up old hash associations before inserting new
	// ones. This prevents stale hash entries from blocking other files.

	if old, exists := db.files[f.Path]; exists {
		db.removeFileTagAssociations(f.Path, old.Tags)
		// M13: only drop the old hash when THIS path actually owns the hash
		// mapping. Duplicate-content files are indexed rather than skipped, so
		// another file may legitimately share the hash; the unconditional
		// delete cleared it from hashesBySection while leaving the other file's
		// hashToPath entry behind, corrupting dedup bookkeeping for a file this
		// one has nothing to do with. (The hashToPath delete below was already
		// ownership-checked; this now mirrors it.)
		if old.FileHash != "" && db.hashToPath[f.Section] != nil && db.hashToPath[f.Section][old.FileHash] == f.Path {
			delete(db.hashesBySection[f.Section], old.FileHash)
			delete(db.hashToPath[f.Section], old.FileHash)
		}
	}

	// For existing file updates, check if the new hash is already owned by a different file.
	// If so, skip updating the hash indexes to avoid orphaning the other file's mapping.
	hashCollision := hash != "" && db.hashesBySection[f.Section][hash] && db.hashToPath[f.Section][hash] != f.Path
	if hashCollision {
		log.Printf("[DEDUP] Hash collision on update: %s in section %q already owned by %s, current: %s â€” keeping existing hash mapping", hash, f.Section, db.hashToPath[f.Section][hash], f.Path)
	}

	db.files[f.Path] = f
	if hash != "" && !hashCollision {
		db.hashesBySection[f.Section][hash] = true
		if db.hashToPath[f.Section] == nil {
			db.hashToPath[f.Section] = make(map[string]string)
		}
		db.hashToPath[f.Section][hash] = f.Path
	}

	if db.filesBySection[f.Section] == nil {
		db.filesBySection[f.Section] = make(map[string]bool)
	}
	db.filesBySection[f.Section][f.Path] = true

	db.addFileTagAssociations(f.Path, f.Tags)
	db.rev.Add(1)
}

// SaveFiles applies a batch of MediaFiles under a single write-lock
// acquisition. It is the bulk counterpart to SaveFile and preserves the
// exact same invariants (tag reverse index, filesBySection, hash indexes)
// per file. Use this from scan/index paths that discover many files at once
// so the write lock is held once for the batch rather than once per file â€”
// Go's sync.RWMutex is write-preferring, so per-file SaveFile calls during
// a scan starve all reader endpoints (/api/files, /api/folders, /api/tags,
// /api/tags/stats) for the scan's entire duration.
//
// The input slice is processed in order; later entries for the same path
// win over earlier ones (same semantics as calling SaveFile repeatedly).
func (db *InMemoryDB) SaveFiles(files []MediaFile) {
	db.mu.Lock()
	defer db.mu.Unlock()
	for _, f := range files {
		db.saveFileLocked(f)
	}
}

// ClearAndSaveFiles atomically replaces ALL data for a section with the given
// file list, under a single write-lock acquisition. It tears down the
// section's previous files (and their tag associations / hash indexes) and
// rebuilds it from `files`, so concurrent readers never observe an empty
// section mid-scan â€” they see either the old set or the new set, never a
// partial/empty window in between.
//
// This is the atomic clear+splice counterpart to ScanImages's batched write.
// Previously the scan flow called db.ClearSection(section) (which deletes
// filesBySection[section], the hash indexes, and all tag associations) and
// THEN walked the directory calling db.SaveFile per file, leaving the
// section completely empty for the entire walk duration. Reader endpoints
// (/api/files, /api/folders, /api/tags/stats) read the maps raw and don't
// consult the scanning flag, so they returned [] for the whole scan. With
// ClearAndSaveFiles the empty window collapses to a single locked splice.
//
// `files` should already be the complete set for the section (typically
// produced by ScanImages's walk). Callers MUST NOT call ClearSection before
// this â€” that would reintroduce the empty window this method exists to
// prevent.
func (db *InMemoryDB) ClearAndSaveFiles(section string, files []MediaFile) {
	db.mu.Lock()
	defer db.mu.Unlock()

	// Tear down the section's previous file entries and their tag
	// associations + hash indexes. This mirrors ClearSection's body but
	// runs under the same lock as the insert below so there's no observable
	// empty gap. (ClearSection itself is left as-is for manga callers.)
	if paths, ok := db.filesBySection[section]; ok {
		for path := range paths {
			if f, exists := db.files[path]; exists {
				db.removeFileTagAssociations(path, f.Tags)
				if f.FileHash != "" {
					if hashes, ok := db.hashesBySection[section]; ok {
						delete(hashes, f.FileHash)
					}
					if htp, ok := db.hashToPath[section]; ok && htp[f.FileHash] == path {
						delete(htp, f.FileHash)
					}
				}
				delete(db.files, path)
			}
		}
		delete(db.filesBySection, section)
	}
	// Reset the hash indexes for the section (ClearSection deletes the keys;
	// here we reset them so saveFileLocked's lazy-init check still works and
	// stale hashes from the old set can't leak into the new set).
	db.hashesBySection[section] = make(map[string]bool)
	db.hashToPath[section] = make(map[string]string)

	for _, f := range files {
		// Preserve the caller's section on each file (defensive â€” scan
		// paths already set it, but a caller passing cross-section files
		// would otherwise corrupt filesBySection for multiple sections).
		f.Section = section
		db.saveFileLocked(f)
	}
}

func (db *InMemoryDB) GetFilesBySection(section string) []MediaFile {
	db.mu.RLock()
	defer db.mu.RUnlock()

	// Use section index for O(1) lookup instead of O(n) scan
	var files []MediaFile
	if paths, ok := db.filesBySection[section]; ok {
		files = make([]MediaFile, 0, len(paths))
		for path := range paths {
			if f, ok := db.files[path]; ok {
				files = append(files, f)
			}
		}
	}

	// Default sort: newest first (mtime descending)
	sort.Slice(files, func(i, j int) bool {
		return files[i].Mtime > files[j].Mtime
	})

	return files
}

func (db *InMemoryDB) GetAllTags() map[string][]string {
	db.mu.RLock()
	defer db.mu.RUnlock()
	result := make(map[string][]string)
	for k, v := range db.tags {
		result[k] = v
	}
	return result
}

// SearchHit is one fuzzy-search result.
type SearchHit struct {
	Type    string `json:"type"` // "series" | "file"
	Name    string `json:"name"`
	Path    string `json:"path,omitempty"`
	Section string `json:"section,omitempty"`
	Score   int    `json:"-"`
}

// Search performs one pass over files + series scoring subsequence and
// substring matches for the query. Results ranked by score.
func (db *InMemoryDB) Search(q string, section string, limit int) []SearchHit {
	if limit <= 0 {
		limit = 20
	}
	ql := strings.ToLower(q)
	db.mu.RLock()
	defer db.mu.RUnlock()
	hits := make([]SearchHit, 0, 32)
	score := func(name string) int {
		nl := strings.ToLower(name)
		if nl == ql {
			return 100
		}
		if idx := strings.Index(nl, ql); idx >= 0 {
			return 60 - min(idx, 30)
		}
		if matchSubsequence(ql, nl) {
			return 20
		}
		return -1
	}
	add := func(hitType, name, path, sec string) {
		if s := score(name); s >= 0 {
			hits = append(hits, SearchHit{Type: hitType, Name: name, Path: path, Section: sec, Score: s})
		}
	}
	for path, f := range db.files {
		if section != "" && f.Section != section {
			continue
		}
		add("file", f.Name, path, f.Section)
	}
	for sec, folders := range db.mangaFolders {
		if section != "" && sec != section {
			continue
		}
		for _, s := range folders {
			add("series", s.Name, s.Name, sec)
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}

func matchSubsequence(q, name string) bool {
	i := 0
	for j := 0; j < len(name) && i < len(q); j++ {
		if q[i] == name[j] {
			i++
		}
	}
	return i == len(q)
}

// SuggestTags returns top tag names matching the query (exact, prefix, then substring).
// SuggestTags returns tag names matching the query for the modal tag editor:
// exact match first, then prefix, then substring, ties broken by count.
// (The search bar uses SuggestTagsPrefix for paheal-style count-desc
// prefix completion.)
func (db *InMemoryDB) SuggestTags(q string, limit int) []TagStat {
	if limit <= 0 {
		limit = 15
	}
	stats := db.GetTagStats("")
	ql := strings.ToLower(q)
	type scored struct {
		t TagStat
		s int
	}
	var matches []scored
	for _, t := range stats {
		tl := strings.ToLower(t.Tag)
		var s int
		if tl == ql {
			s = 100
		} else if strings.HasPrefix(tl, ql) {
			s = 60
		} else if strings.Contains(tl, ql) {
			s = 40
		} else {
			continue
		}
		matches = append(matches, scored{t, s})
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].s != matches[j].s {
			return matches[i].s > matches[j].s
		}
		return matches[i].t.Count > matches[j].t.Count
	})
	if len(matches) > limit {
		matches = matches[:limit]
	}
	out := make([]TagStat, len(matches))
	for i, m := range matches {
		out[i] = m.t
	}
	return out
}

// AutocompleteTags is the search-bar tag completion (paheal parity):
// case-insensitive PREFIX match on the query, ordered by usage count
// descending, section-scoped when a section is given.
func (db *InMemoryDB) AutocompleteTags(q string, section string, limit int) []TagStat {
	if limit <= 0 {
		limit = 100
	}
	stats := db.GetTagStats(section)
	ql := strings.ToLower(q)
	var matches []TagStat
	for _, t := range stats {
		if strings.HasPrefix(strings.ToLower(t.Tag), ql) {
			matches = append(matches, t)
		}
	}
	// GetTagStats is already count-desc + name-sorted; the filter preserves
	// that order.
	if len(matches) > limit {
		matches = matches[:limit]
	}
	return matches
}

func (db *InMemoryDB) SaveMangaFolders(section string, folders []Series) {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.rev.Add(1)

	// Note: Manga MediaFile entries built from ImageRef only have Path, Name, Type,
	// and Section â€” Mtime, FileSize, Number, and Tags are zero-valued. These fields
	// are not needed for manga serving (the API serves folder structure, not files),
	// but consumers relying on those fields for manga images should be aware of this.
	// Remove old file entries and their tag associations for this section.
	if oldPaths, ok := db.filesBySection[section]; ok {
		for path := range oldPaths {
			if f, exists := db.files[path]; exists {
				for _, tag := range f.Tags {
					t := strings.ToLower(tag)
					db.tags[t] = removeFromSlice(db.tags[t], path)
					if len(db.tags[t]) == 0 {
						delete(db.tags, t)
					}
				}
				delete(db.files, path)
			}
		}
	}
	db.filesBySection[section] = make(map[string]bool)
	db.hashesBySection[section] = make(map[string]bool)
	db.hashToPath[section] = make(map[string]string)
	for _, s := range folders {
		for _, ch := range s.Chapters {
			for _, img := range ch.Images {
				f := MediaFile{
					Path:    img.Path,
					Name:    img.Name,
					Type:    "image",
					Section: section,
				}
	// M12 (detection): db.files is keyed by section-RELATIVE path, so two
	// sections holding the same relative path share one entry and the later
	// writer wins. Making the key section-qualified would require re-keying the
	// tag reverse index (which stores bare paths) and reworking every
	// path-only lookup in the API layer — a much larger change than fits here.
	// Until that is done, at least make the collision visible: log it once per
	// path so the operator can rename one of the two files instead of silently
	// losing tags/hash bookkeeping to whichever section scanned last.
	if prev, exists := db.files[f.Path]; exists && prev.Section != f.Section {
		if !db.pathCollisions[f.Path] {
			db.pathCollisions[f.Path] = true
			log.Printf("[DB] WARNING: relative path %q exists in both sections %q and %q; db.files is keyed by path alone (M12), so tag/hash updates for this path now apply to %q. Rename the file in one section to disambiguate.", f.Path, prev.Section, f.Section, f.Section)
		}
	}

	db.files[f.Path] = f
				db.filesBySection[section][f.Path] = true
			}
		}
	}

	db.mangaFolders[section] = folders
}

// ClearSection removes all data for a section before re-scanning.
// This prevents stale entries from files that have been deleted or renamed.
func (db *InMemoryDB) ClearSection(section string) {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.rev.Add(1)

	// Remove all files in this section and their tag associations
	if paths, ok := db.filesBySection[section]; ok {
		for path := range paths {
			if f, exists := db.files[path]; exists {
				// Remove tag associations for this file
				for _, tag := range f.Tags {
					tag = strings.ToLower(tag)
					db.tags[tag] = removeFromSlice(db.tags[tag], path)
					if len(db.tags[tag]) == 0 {
						delete(db.tags, tag)
					}
				}
				delete(db.files, path)
			}
		}
		delete(db.filesBySection, section)
	}

	delete(db.hashesBySection, section)
	delete(db.hashToPath, section)

	// Clear manga folders for this section (manga/h-manga)
	delete(db.mangaFolders, section)
}

func (db *InMemoryDB) GetMangaFolders(section string) []Series {
	db.mu.RLock()
	defer db.mu.RUnlock()
	if folders, ok := db.mangaFolders[section]; ok {
		return folders
	}
	return []Series{}
}

func (db *InMemoryDB) SetScanning(section string, scanning bool) {
	db.scanningMu.Lock()
	defer db.scanningMu.Unlock()
	db.scanning[section] = scanning
}

func (db *InMemoryDB) IsScanning(section string) bool {
	db.scanningMu.RLock()
	defer db.scanningMu.RUnlock()
	return db.scanning[section]
}

// TrySetScanning atomically checks if a section is NOT scanning, and if so,
// sets it to scanning and returns true. This eliminates TOCTOU races between
// the check and the set.
func (db *InMemoryDB) TrySetScanning(section string) bool {
	db.scanningMu.Lock()
	defer db.scanningMu.Unlock()
	if db.scanning[section] {
		return false
	}
	db.scanning[section] = true
	return true
}

// SetLastReindex records the most recent reindex outcome for a section. Safe
// to call from the reindex goroutine; a later polling client reads via
// GetLastReindex.
func (db *InMemoryDB) SetLastReindex(section string, r reindexResult) {
	db.lastReindexMu.Lock()
	defer db.lastReindexMu.Unlock()
	db.lastReindex[section] = r
}

// GetLastReindex returns the most recent reindex result for the section.
// The boolean return is false when no reindex has ever finished for that
// section. While a new reindex is in flight, the PRIOR result is still
// returned (if any) â€” callers should pair this with IsScanning to tell
// "in flight" from "finished".
func (db *InMemoryDB) GetLastReindex(section string) (reindexResult, bool) {
	db.lastReindexMu.RLock()
	defer db.lastReindexMu.RUnlock()
	r, ok := db.lastReindex[section]
	return r, ok
}

func (db *InMemoryDB) GetFileSection(path string) string {
	db.mu.RLock()
	defer db.mu.RUnlock()
	if f, ok := db.files[path]; ok {
		return f.Section
	}
	return ""
}

// GetTagStats returns tag counts sorted by frequency.
// If section is non-empty, only counts files belonging to that section.
// Results are served from a rev-versioned per-section memo: the tag bar
// hits this (directly and via AutocompleteTags) on every keystroke, and
// the full iterate-every-tag-x-every-path + sort used to run per request.
func (db *InMemoryDB) GetTagStats(section string) []TagStat {
	rev := db.rev.Load()

	db.tagStatsMu.Lock()
	defer db.tagStatsMu.Unlock()
	if batch, ok := db.tagStatsCache[section]; ok && batch.rev == rev {
		out := make([]TagStat, len(batch.stats))
		copy(out, batch.stats)
		return out
	}

	// If filtering by section, build a set of paths in that section for O(1) lookup
	db.mu.RLock()
	var sectionPaths map[string]bool
	if section != "" {
		sectionPaths = db.filesBySection[section]
	}

	stats := make([]TagStat, 0, len(db.tags))
	for tag, paths := range db.tags {
		count := 0
		for _, p := range paths {
			// Skip duplicate paths (defensive)
			if sectionPaths != nil {
				// Only count files in the specified section
				if !sectionPaths[p] {
					continue
				}
			}
			count++
		}
		if count > 0 {
			stats = append(stats, TagStat{
				Tag:   tag,
				Count: count,
			})
		}
	}
	db.mu.RUnlock()

	// Sort by count descending, then by name
	sort.Slice(stats, func(i, j int) bool {
		if stats[i].Count != stats[j].Count {
			return stats[i].Count > stats[j].Count
		}
		return stats[i].Tag < stats[j].Tag
	})

	db.tagStatsCache[section] = tagStatsBatch{rev: rev, stats: stats}

	out := make([]TagStat, len(stats))
	copy(out, stats)
	return out
}

// sortMediaFiles sorts in place per the gallery sort modes, mirroring the
// client's filterAndSortFiles, with a stable path tiebreaker so offset
// pagination never drops/duplicates items.
func sortMediaFiles(files []MediaFile, sortMode string) {
	if sortMode == "number_asc" {
		sort.Slice(files, func(i, j int) bool {
			ni, nj := 0, 0
			if files[i].Number != nil {
				ni = *files[i].Number
			}
			if files[j].Number != nil {
				nj = *files[j].Number
			}
			if ni != nj {
				return ni < nj
			}
			return files[i].Path < files[j].Path
		})
		return
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].Mtime != files[j].Mtime {
			return files[i].Mtime > files[j].Mtime
		}
		return files[i].Path < files[j].Path
	})
}

// sortedSectionFiles returns the full section file list sorted per sortMode,
// served from a rev-versioned memo. On a cache miss the snapshot is gathered
// under a short RLock and the O(n log n) sort runs OUTSIDE any DB lock, so a
// gallery request can never hold readers hostage behind another request's
// sort. Callers receive a private copy safe for in-place filtering.
func (db *InMemoryDB) sortedSectionFiles(section, sortMode string) []MediaFile {
	rev := db.rev.Load()
	key := section + "|" + sortMode

	db.sortedQueryMu.Lock()
	batch, ok := db.sortedQueryCache[key]
	if !ok || batch.rev != rev {
		db.mu.RLock()
		paths := db.filesBySection[section]
		all := make([]MediaFile, 0, len(paths))
		for p := range paths {
			if f, exists := db.files[p]; exists {
				all = append(all, f)
			}
		}
		db.mu.RUnlock()
		sortMediaFiles(all, sortMode)
		batch = sortedQueryBatch{rev: rev, files: all}
		db.sortedQueryCache[key] = batch
	}
	db.sortedQueryMu.Unlock()

	out := make([]MediaFile, len(batch.files))
	copy(out, batch.files)
	return out
}

// QueryFiles returns the files of a section after server-side tag / free-text
// search / favorites filtering and sorting. It backs the paginated gallery
// endpoint, which slices the result into a single page - the client receives
// only what is visible instead of the entire library on every section switch.
// The returned slice's order is the final sort order.
func (db *InMemoryDB) QueryFiles(section, tag, search string, favorites map[string]bool, sortMode string) []MediaFile {
	var candidates []MediaFile
	if tag != "" {
		db.mu.RLock()
		paths, ok := db.tags[strings.ToLower(tag)]
		if !ok {
			db.mu.RUnlock()
			return nil
		}
		sectionPaths := db.filesBySection[section]
		seen := make(map[string]bool, len(paths))
		for _, p := range paths {
			if seen[p] {
				continue
			}
			seen[p] = true
			if sectionPaths != nil && !sectionPaths[p] {
				continue
			}
			if f, exists := db.files[p]; exists {
				candidates = append(candidates, f)
			}
		}
		db.mu.RUnlock()
	} else {
		// Untagged gallery: served from the rev-keyed sorted memo. The old
		// path copied every file and sorted under one RLock per request —
		// with a 100k+ library that is 100-300ms of CPU serialized against
		// scan write-locks, and every rev bump (scan/verify/tag edit)
		// invalidated every ETag at once, so a scan's aftermath was a
		// stampede of full copy+sort requests.
		candidates = db.sortedSectionFiles(section, sortMode)
	}

	if search != "" {
		terms := strings.Fields(strings.ToLower(search))
		if len(terms) > 0 {
			filtered := candidates[:0]
			for _, f := range candidates {
				name := strings.ToLower(f.Name)
				match := true
				for _, term := range terms {
					if !strings.Contains(name, term) {
						match = false
						break
					}
				}
				if match {
					filtered = append(filtered, f)
				}
			}
			candidates = filtered
		}
	}

	if favorites != nil {
		filtered := candidates[:0]
		for _, f := range candidates {
			if favorites[f.Path] {
				filtered = append(filtered, f)
			}
		}
		candidates = filtered
	}

	// The untagged path is already sorted by the memo; only the tag-filtered
	// path still needs the (bounded) sort here.
	if tag != "" {
		sortMediaFiles(candidates, sortMode)
	}

	return candidates
}

// GetFilesByTag returns all files with a specific tag.
// If section is non-empty, only returns files in that section.
// Results are deduplicated to prevent double-counting.
func (db *InMemoryDB) GetFilesByTag(tag, section string) []MediaFile {
	db.mu.RLock()
	defer db.mu.RUnlock()

	tag = strings.ToLower(tag)
	paths, ok := db.tags[tag]
	if !ok {
		return []MediaFile{}
	}

	seen := make(map[string]bool, len(paths))
	files := make([]MediaFile, 0, len(paths))
	for _, path := range paths {
		// Skip duplicates (defensive - should not happen after SaveFile fix)
		if seen[path] {
			continue
		}
		seen[path] = true

		f, exists := db.files[path]
		if !exists {
			continue
		}

		// Filter by section if specified
		if section != "" && f.Section != section {
			continue
		}

		files = append(files, f)
	}
	return files
}

// Tag limits (L7). Tag names arrive from the admin console and from bulk
// operations with no bounds; every name lands in db.tags (a reverse index held
// in memory) and is rewritten into the section index JSON on every save, so an
// unbounded name or a junk-filled file costs memory and I/O forever.
const (
	maxTagNameLen  = 64
	maxTagsPerFile = 500
)

// sanitizeTags trims names, drops empties and over-long entries, caps the count
// per file, and reports how many entries were dropped.
func sanitizeTags(tags []string) ([]string, int) {
	out := make([]string, 0, len(tags))
	dropped := 0
	for _, raw := range tags {
		t := strings.TrimSpace(raw)
		if t == "" || len(t) > maxTagNameLen {
			dropped++
			continue
		}
		out = append(out, t)
	}
	if len(out) > maxTagsPerFile {
		dropped += len(out) - maxTagsPerFile
		out = out[:maxTagsPerFile]
	}
	return out, dropped
}

// UpdateFileTags updates tags for a specific file
func (db *InMemoryDB) UpdateFileTags(path string, newTags []string) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	file, ok := db.files[path]
	if !ok {
		return fmt.Errorf("file not found: %s", path)
	}

	newTags, dropped := sanitizeTags(newTags)
	if dropped > 0 {
		log.Printf("[TAGS] Dropped %d invalid/over-cap tag(s) while updating %s (max %d chars, max %d per file)",
			dropped, path, maxTagNameLen, maxTagsPerFile)
	}

	// Remove file from old tag associations (shared invariant helper).
	db.removeFileTagAssociations(path, file.Tags)

	// Update file tags (deduplicate to prevent duplicate tag entries)
	file.Tags = dedupeTags(newTags)
	db.files[path] = file

	// Add file to new tag associations (shared invariant helper).
	db.addFileTagAssociations(path, file.Tags)

	// H2: tag edits change what /api/gallery/files returns for a tag-filtered
	// query, and that endpoint's ETag is built from rev + query params. Without
	// a bump here the client's revalidation keeps matching the previous ETag
	// and gets a permanent 304, so the edited page stays stale until the next
	// unrelated mutation.
	db.rev.Add(1)

	return nil
}

// removeFileTagAssociations drops the file at path from every tag it
// currently belongs to in db.tags, deleting tag keys that become empty.
// Caller MUST hold db.mu (the write lock).
//
// This is the single source of truth for the "tear down a file's old tag
// associations" invariant, shared by BulkUpdateTags and SaveFile so the
// reverse-index maintenance cannot drift between them.
func (db *InMemoryDB) removeFileTagAssociations(path string, oldTags []string) {
	for _, tag := range oldTags {
		lc := strings.ToLower(tag)
		db.tags[lc] = removeFromSlice(db.tags[lc], path)
		if len(db.tags[lc]) == 0 {
			delete(db.tags, lc)
		}
	}
}

// addFileTagAssociations appends the file at path to every tag in newTags
// in the db.tags reverse index. Caller MUST hold db.mu (the write lock).
//
// This is the companion to removeFileTagAssociations and the single source
// of truth for the "add a file's new tag associations" invariant, shared by
// SaveFile, UpdateFileTags, and BulkUpdateTags so the reverse-index rebuild
// cannot drift between them.
func (db *InMemoryDB) addFileTagAssociations(path string, newTags []string) {
	for _, tag := range newTags {
		lc := strings.ToLower(tag)
		db.tags[lc] = append(db.tags[lc], path)
	}
}

// BulkUpdateTags performs bulk tag operations
func (db *InMemoryDB) BulkUpdateTags(paths []string, add, remove, set []string) map[string]interface{} {
	// L7: bound the tag names up front — see sanitizeTags.
	var droppedAdd, droppedRemove, droppedSet int
	add, droppedAdd = sanitizeTags(add)
	remove, droppedRemove = sanitizeTags(remove)
	set, droppedSet = sanitizeTags(set)
	if droppedAdd+droppedRemove+droppedSet > 0 {
		log.Printf("[TAGS] Bulk update: dropped %d add / %d remove / %d set tag(s) as invalid or over-cap (max %d chars, max %d per file)",
			droppedAdd, droppedRemove, droppedSet, maxTagNameLen, maxTagsPerFile)
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	updated := 0
	errors := []string{}

	for _, path := range paths {
		file, ok := db.files[path]
		if !ok {
			errors = append(errors, fmt.Sprintf("file not found: %s", path))
			continue
		}

		// Remove old tag associations (shared invariant helper).
		db.removeFileTagAssociations(path, file.Tags)

		// Apply operations in order: remove, set, add
		tagSet := make(map[string]bool)
		for _, tag := range file.Tags {
			tagSet[strings.ToLower(tag)] = true
		}

		// Remove
		for _, tag := range remove {
			delete(tagSet, strings.ToLower(tag))
		}

		// Set (replaces all)
		if len(set) > 0 {
			tagSet = make(map[string]bool)
			for _, tag := range set {
				tagSet[strings.ToLower(tag)] = true
			}
		}

		// Add
		for _, tag := range add {
			tagSet[strings.ToLower(tag)] = true
		}

		// Convert back to slice and deduplicate
		newTags := make([]string, 0, len(tagSet))
		for tag := range tagSet {
			newTags = append(newTags, tag)
		}
		file.Tags = dedupeTags(newTags)
		// L7: the union of existing + added tags can still exceed the per-file
		// cap even when every input name was valid.
		if len(file.Tags) > maxTagsPerFile {
			file.Tags = file.Tags[:maxTagsPerFile]
		}
		db.files[path] = file

		// Add new tag associations (shared invariant helper).
		db.addFileTagAssociations(path, file.Tags)

		updated++
	}

	// H2: see UpdateFileTags — the paginated gallery's ETag must move when the
	// tag reverse index changes or filtered pages revalidate as 304 forever.
	if updated > 0 {
		db.rev.Add(1)
	}

	return map[string]interface{}{
		"updated": updated,
		"errors":  errors,
	}
}

// FlushTags removes the given tags from every file in the database.
// If flushAll is true, ALL tags are removed from every file (a full flush);
// otherwise only the tags in the tags list (lowercased) are removed.
// Only files whose tag set actually changes are counted as updated.
// The optional section filter restricts the operation to files in that
// section (empty string = all sections).
//
// This is the backend for the Tag Management "Flush All Tags" / "Flush
// Selected Tags" buttons. To avoid the TOCTOU bug a snapshot/compute/apply
// split would introduce (a concurrent UpdateFileTags between snapshot and
// apply would be clobbered by the stale snapshot, desyncing db.tags from
// db.files), the whole operation runs under db.mu.Lock(). The O(k^2)
// concern from per-file removeFromSlice is avoided by only touching the
// reverse index for tags actually removed from each file, and by not
// rebuilding db.tags entries that don't change.
//
// Phase 1 (under RLock) scopes the candidate path set to avoid iterating
// every file for a targeted flush: for a targeted flush, only paths that
// currently hold one of the target tags (via db.tags) are candidates; for
// a full flush, all tagged files are candidates.
func (db *InMemoryDB) FlushTags(tags []string, section string, flushAll bool) map[string]interface{} {
	// Build the set of tags to remove (lowercased).
	removeSet := make(map[string]bool, len(tags))
	for _, t := range tags {
		removeSet[strings.ToLower(t)] = true
	}

	// Phase 1: collect the candidate path set under a short read lock.
	// For a targeted flush we use db.tags to scope to only files that
	// actually hold one of the target tags â€” O(files_with_target_tags)
	// instead of O(all_files). For a full flush we must visit every tagged
	// file. We only collect paths here (not tag slices) so the lock hold
	// time is minimal and Phase 3 re-reads the CURRENT tags under the
	// write lock, eliminating the stale-snapshot TOCTOU window.
	db.mu.RLock()
	var candidatePaths []string
	if flushAll {
		// Full flush: every tagged file is a candidate.
		if section != "" {
			if set, ok := db.filesBySection[section]; ok {
				candidatePaths = make([]string, 0, len(set))
				for p := range set {
					if f, ok := db.files[p]; ok && len(f.Tags) > 0 {
						candidatePaths = append(candidatePaths, p)
					}
				}
			}
		} else {
			candidatePaths = make([]string, 0, len(db.files))
			for p, f := range db.files {
				if len(f.Tags) > 0 {
					candidatePaths = append(candidatePaths, p)
				}
			}
		}
	} else {
		// Targeted flush: only files that hold one of the target tags.
		// Use db.tags[lc] to find them in O(files_with_target_tags) rather
		// than scanning every file. Deduplicate paths that hold multiple
		// target tags.
		seen := make(map[string]bool)
		for lc := range removeSet {
			for _, p := range db.tags[lc] {
				if section != "" {
					if f, ok := db.files[p]; !ok || f.Section != section {
						continue
					}
				}
				if !seen[p] {
					seen[p] = true
					candidatePaths = append(candidatePaths, p)
				}
			}
		}
	}
	db.mu.RUnlock()

	// Phase 2: apply under the write lock. Re-read each file's CURRENT
	// tags (not a stale snapshot) and recompute the removal against the
	// live set. This eliminates the TOCTOU window: any concurrent
	// UpdateFileTags/SaveFile that ran between Phase 1 and now has already
	// updated file.Tags and db.tags, and we operate on that updated state.
	// The reverse index is maintained per-file via removeFileTagAssociations
	// (tear down old) + re-append survivors, so db.tags stays consistent
	// with db.files at every point.
	db.mu.Lock()
	updated := 0
	removedTagInstances := 0

	// flushPath applies the flush to one file against its CURRENT tag list,
	// under the held write lock. Only the being-flushed tag's association is
	// torn down in db.tags; survivor tags are left untouched, avoiding the
	// O(N^2) teardown+re-append that removeFileTagAssociations + re-add would
	// incur for popular survivor tags during a full flush.
	flushPath := func(path string) {
		file, ok := db.files[path]
		if !ok || len(file.Tags) == 0 {
			return
		}
		if section != "" && file.Section != section {
			return
		}

		newTags := make([]string, 0, len(file.Tags))
		changed := false
		for _, tag := range file.Tags {
			lc := strings.ToLower(tag)
			if flushAll || removeSet[lc] {
				changed = true
				removedTagInstances++
				db.tags[lc] = removeFromSlice(db.tags[lc], path)
				if len(db.tags[lc]) == 0 {
					delete(db.tags, lc)
				}
			} else {
				newTags = append(newTags, tag)
			}
		}
		if !changed {
			return
		}

		// Write the new tag set. Survivor associations in db.tags were never
		// removed, so no re-append is needed â€” the reverse index stays
		// consistent with db.files under the held write lock.
		file.Tags = newTags
		db.files[path] = file
		updated++
	}

	for _, path := range candidatePaths {
		flushPath(path)
	}

	// L18: Phase 1 collected the candidate set under RLock, so a file tagged
	// with a flushed tag after Phase 1 was never a candidate. The reverse
	// index is authoritative, so drain it while still holding the write lock.
	// Terminates on "no progress": anything still listed after a pass either
	// belongs to another section (legitimately untouched when a section filter
	// is set) or is already clean. With no concurrent tag edit the drain costs
	// a handful of map lookups and zero work.
	for {
		var stragglers []string
		if flushAll {
			for _, paths := range db.tags {
				stragglers = append(stragglers, paths...)
			}
		} else {
			for lc := range removeSet {
				stragglers = append(stragglers, db.tags[lc]...)
			}
		}
		if len(stragglers) == 0 {
			break
		}
		before := removedTagInstances
		for _, path := range stragglers {
			flushPath(path)
		}
		if removedTagInstances == before {
			break
		}
	}

	// H2: see UpdateFileTags.
	if updated > 0 {
		db.rev.Add(1)
	}
	db.mu.Unlock()

	return map[string]interface{}{
		"updated":               updated,
		"removed_tag_instances": removedTagInstances,
		"flushed_all":           flushAll,
	}
}

// ScanDirectory rescans a specific directory/folder within a section.
// For images, it does a full rescan of the section.
// For manga/h-manga, it rescans the entire section structure (folder-level granularity).
// When quick=true, it runs a lightweight verification instead of a full clear-and-rescan.
func (db *InMemoryDB) ScanDirectory(section, folder string, quick bool) error {
	cfg := getCurrentConfig()
	if cfg == nil {
		return fmt.Errorf("config not initialized")
	}
	dir := cfg.Directories[section]
	if dir == "" {
		return fmt.Errorf("directory not configured for section %s", section)
	}

	// L5: `folder` is advisory. There is no subtree-scoped rescan for the
	// images section (ScanImages walks the whole library and atomically
	// replaces the section), and manga sections are re-read at series
	// granularity anyway, so a folder-scoped request always becomes a
	// whole-section job. Say so instead of printing a path that implies a
	// narrower scan.
	if folder != "" {
		log.Printf("[SCAN] Rescanning ALL of %s (quick=%v) — folder %q cannot be scanned in isolation", section, quick, folder)
	} else {
		log.Printf("[SCAN] Rescanning %s (quick=%v)", section, quick)
	}

	if quick {
		// Quick mode: verify and only update if changes detected.
		// verifySection handles its own scanning lock via TrySetScanning.
		verifySection(cfg, db, section)
		return nil
	}

	// Full rescan: clear and rebuild.
	// rescanSection handles its own scanning lock via TrySetScanning.
	rescanSection(cfg, section, dir, db)
	return nil
}

// rescanSection performs a full rescan of a single section, clearing stale data first.
// This handles both newly added files and files that have been deleted.
func rescanSection(cfg *Config, section, dir string, db *InMemoryDB) {
	if !db.TrySetScanning(section) {
		log.Printf("[RESCAN] Skipping %s â€” scan already in progress", section)
		return
	}
	defer db.SetScanning(section, false)

	var prevMangaState map[string][]string
	var prevArchiveState map[string][]string
	isMangaSection := section == SectionManga || section == SectionHManga
	// Gate on either notifier being configured so Discord-only setups
	// also produce notifications (the original gn-only gate silently
	// disabled Discord-only chapter notifications too).
	gn := getGotifyNotifier()
	dn := getDiscordNotifier()
	notifiersActive := gn != nil || dn != nil
	if notifiersActive && isMangaSection {
		if section == SectionHManga {
			// h-manga notifies on archive additions, not new chapter
			// subdirectories. Snapshot the disk-derived archive set so a
			// later rescan can diff against it.
			prevArchiveState = getHMangaArchiveSnapshot(dir)
		} else {
			prevMangaState = getMangaChapterSnapshot(db, section)
		}
	}

	// For manga sections, clear stale data before re-scanning so removed
	// files disappear (SaveMangaFolders tears down old file/tag entries but
	// not the folder list itself, so ClearSection is still needed). For the
	// images section we DON'T clear here: ScanImages walks the directory and
	// calls db.ClearAndSaveFiles at the end, which atomically swaps the old
	// set for the new one under a single write lock. Clearing first would
	// leave the section empty for the entire walk and readers would observe
	// [] mid-scan.
	start := time.Now()
	switch section {
	case SectionImages:
		ctx, cancel := context.WithTimeout(context.Background(), scanTimeoutDuration())
		defer cancel()
		if err := ScanImages(ctx, dir, db, section); err != nil {
			log.Printf("[RESCAN ERROR] Failed to rescan %s: %v", section, err)
			return
		}
		files := db.GetFilesBySection(section)
		metrics.FilesScanned.Add(uint64(len(files)))
		log.Printf("[RESCAN] Completed %s: %d files (%v)", section, len(files), time.Since(start))
	case SectionManga:
		db.ClearSection(section)
		folders := ScanMangaStructure(dir)
		db.SaveMangaFolders(section, folders)
		log.Printf("[RESCAN] Completed %s: %d folders (%v)", section, len(folders), time.Since(start))
	case SectionHManga:
		db.ClearSection(section)
		folders := ScanHMangaStructure(dir)
		db.SaveMangaFolders(section, folders)
		log.Printf("[RESCAN] Completed %s: %d folders (%v)", section, len(folders), time.Since(start))
	}

	if err := saveSectionIndex(cfg, db, section); err != nil {
		log.Printf("[RESCAN] Failed to save index for %s: %v", section, err)
	}

	// Notifications fire in the background. A dead or rate-limited notifier
	// costs ~10-20s per series (gotify postMessage + re-auth retry, Discord
	// lazy Start with two 15s HTTP timeouts, 429 backoff); the old inline
	// loop kept scan handlers pinned for minutes on "new chapter" floods,
	// holding an API limiter slot and (for the synchronous scan handler)
	// the client's request open for the entire backlog. The index is
	// already saved; the response never waits on network pushes.
	if notifiersActive && isMangaSection {
		go func() {
			if section == SectionHManga && prevArchiveState != nil {
				currentArchiveState := getHMangaArchiveSnapshot(dir)
				newArchives := diffHMangaArchives(prevArchiveState, currentArchiveState)
				notifyNewArchives(newArchives, section, gn, dn)
			} else {
				currentFolders := db.GetMangaFolders(section)
				newChapters := diffMangaChapters(prevMangaState, currentFolders, section)
				if len(newChapters) > 0 {
					grouped := make(map[string][]string)
					for _, nc := range newChapters {
						grouped[nc.Series] = append(grouped[nc.Series], nc.Chapter)
					}
					for series, chapters := range grouped {
						if gn != nil {
							gn.NotifyBatch(series, section, chapters)
						}
						if dn != nil {
							dn.NotifyBatch(series, section, chapters)
						}
					}
				}
			}
		}()
	}

	// Bulk-warm the thumbnail disk cache for this section after every scan
	// (images, manga, and h-manga use the same transcoded-thumb pipeline).
	// Without this, a fresh scan leaves every thumbnail missing and the
	// first browse streams originals (or, since the full-size fallback was
	// removed, 202s). Audit finds files whose thumb isn't on disk yet; the
	// pool's bounded-wait request path then always HITs. Runs in the
	// background — the scan response must not wait on N decodes.
	go func() {
		audit, _ := thumbnailPool.AuditSection(section, db)
		if audit.Missing == 0 {
			return
		}
		log.Printf("[THUMB] Pre-warming %d thumbnails for %s", audit.Missing, section)
		prewarmThumbnails(thumbnailPool, section, audit.MissingFiles)
		log.Printf("[THUMB] Pre-warm complete for %s", section)
	}()
}

// snapshotSectionDirs copies cfg.Directories under configMu (L17), so callers
// that iterate it on a background loop can never observe a concurrent map
// write from a config handler.
func snapshotSectionDirs(cfg *Config) map[string]string {
	if cfg == nil {
		return nil
	}
	configMu.Lock()
	defer configMu.Unlock()
	out := make(map[string]string, len(cfg.Directories))
	for k, v := range cfg.Directories {
		out[k] = v
	}
	return out
}

// startPeriodicRescan launches a background goroutine that periodically rescans
// all configured directories. It waits for the initial scan to complete (initialWait)
// before starting the periodic timer.
func startPeriodicRescan(cfg *Config, db *InMemoryDB, initialWait time.Duration) {
	if !cfg.WatchDirectories {
		log.Println("[RESCAN] Periodic rescan disabled (watch_directories=false)")
		return
	}

	interval := time.Duration(cfg.RescanIntervalSec) * time.Second
	if interval < 30*time.Second {
		interval = 30 * time.Second
		log.Printf("[RESCAN] Rescan interval too low, clamped to 30s")
	}

	go func() {
		// Wait for initial startup scan to finish before starting periodic scans
		time.Sleep(initialWait)

		log.Printf("[RESCAN] Starting periodic rescan every %v", interval)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		// Cache culls (CullDeletedSources: full recursive cache-tree walk;
		// EnforceSizeCap: walk + stat + sort of every cache entry, incl.
		// responsive/ and .ph) used to run at full verify frequency, piling
		// a second full-tree IO storm on top of the verify walk every tick.
		// Reaping orphaned/over-cap thumbnails is not a 10-minute concern —
		// run the culls roughly hourly (scaled to the configured interval)
		// while verify keeps its original cadence.
		cullEvery := int(time.Hour / interval)
		if cullEvery < 1 {
			cullEvery = 1
		}
		tickNum := 0
		for range ticker.C {
			tickNum++
			// L17: snapshot the section map under configMu rather than
			// iterating the live shared *Config. Today Directories is never
			// mutated at runtime, but a runtime config write while this loop
			// iterates the same map is a fatal concurrent-map crash, not just
			// a data race — copying it here removes the assumption for free.
			// (The scalar reads below — RescanIntervalSec/ThumbnailCacheMB —
			// are read-only after startup and stay on the live pointer.)
			for section, dir := range snapshotSectionDirs(cfg) {
				if dir == "" {
					continue
				}
				// Skip if a scan is already in progress for this section
				if db.IsScanning(section) {
					log.Printf("[RESCAN] Skipping %s â€” scan already in progress", section)
					continue
				}
				log.Printf("[RESCAN] Starting periodic verify for %s", section)
				// Use verifySection instead of rescanSection for periodic checks.
				// This only writes indexes when changes are detected, avoiding
				// unnecessary archive entries every rescan interval.
				verifySection(cfg, db, section)
			}
			if thumbnailPool != nil && tickNum%cullEvery == 0 {
				if deleted := thumbnailPool.CullDeletedSources(db); deleted > 0 {
					log.Printf("[CACHE CULL] Removed %d orphaned thumbnail(s) for deleted sources", deleted)
				}
				if cacheCap := int64(cfg.ThumbnailCacheMB) * 1024 * 1024; cacheCap > 0 {
					if deleted := thumbnailPool.EnforceSizeCap(cacheCap); deleted > 0 {
						log.Printf("[CACHE CULL] Size cap (%d MB): removed %d old file(s)", cfg.ThumbnailCacheMB, deleted)
					}
				}
			}
		}
	}()
}

// TagStat represents tag statistics
type TagStat struct {
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

// Helper function to remove string from slice
func removeFromSlice(slice []string, s string) []string {
	result := make([]string, 0, len(slice))
	for _, item := range slice {
		if item != s {
			result = append(result, item)
		}
	}
	return result
}

// ============================================================
// Rate Limiter
// ============================================================

type RateLimiter struct {
	tokens   chan struct{}
	interval time.Duration
	stopCh   chan struct{}
}

func NewRateLimiter(rps int, burst int) *RateLimiter {
	if rps <= 0 {
		rps = 100
	}
	if burst <= 0 {
		burst = 20
	}

	rl := &RateLimiter{
		tokens:   make(chan struct{}, burst),
		interval: time.Second / time.Duration(rps),
		stopCh:   make(chan struct{}),
	}
	// Fill initial tokens
	for i := 0; i < burst; i++ {
		rl.tokens <- struct{}{}
	}
	// Replenish tokens
	go rl.replenish()
	return rl
}

func (rl *RateLimiter) replenish() {
	ticker := time.NewTicker(rl.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			select {
			case rl.tokens <- struct{}{}:
			default:
			}
		case <-rl.stopCh:
			return
		}
	}
}

func (rl *RateLimiter) Stop() {
	close(rl.stopCh)
}

func (rl *RateLimiter) Allow() bool {
	select {
	case <-rl.tokens:
		return true
	default:
		return false
	}
}

func RateLimitMiddleware(limiter *RateLimiter) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !limiter.Allow() {
			c.JSON(429, gin.H{"error": "Rate limit exceeded. Slow down."})
			c.Abort()
			return
		}
		c.Next()
	}
}

// ============================================================
// Connection Limiter
// ============================================================

type ConnectionLimiter struct {
	sem chan struct{}
}

func NewConnectionLimiter(max int) *ConnectionLimiter {
	if max <= 0 {
		max = 50
	}
	return &ConnectionLimiter{sem: make(chan struct{}, max)}
}

func (cl *ConnectionLimiter) Acquire(ctx context.Context) error {
	select {
	case cl.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (cl *ConnectionLimiter) Release() {
	select {
	case <-cl.sem:
	default:
	}
}

func ConnectionLimitMiddleware(limiter *ConnectionLimiter, acquireTimeout time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), acquireTimeout)
		defer cancel()

		if err := limiter.Acquire(ctx); err != nil {
			c.JSON(503, gin.H{"error": "Server busy, try again later"})
			c.Abort()
			return
		}
		defer limiter.Release()
		c.Next()
	}
}

// ============================================================
// Minimum Write Rate Middleware
// ============================================================

// minWriteRateWriter wraps gin.ResponseWriter to track bytes written
// and enforce a minimum write rate. If the client is receiving data
// slower than the configured minimum rate, the connection is terminated.
// As long as data is flowing at or above the minimum rate, the connection
// stays alive indefinitely â€” allowing large media streams on fast connections.
//
// All fields accessed by the monitor goroutine are protected by mu.
// Write/WriteString are called from the handler goroutine; checkRate
// and field reads are called from the monitor goroutine.
type minWriteRateWriter struct {
	gin.ResponseWriter
	mu           sync.Mutex
	minRate      int           // minimum bytes per second
	initialDelay time.Duration // initial grace period before rate enforcement
	bytesWritten int64         // total bytes written since last rate check
	lastWrite    time.Time     // time of last successful Write call
	lastCheck    time.Time     // time of last rate check/reset
	startTime    time.Time     // time the handler started
	handlerDone  atomic.Bool   // set when the handler has returned; prevents late abort actions
	// dead is set under mu by the monitor immediately before it hijacks the
	// connection (M11). Writes that start after that point fail fast instead of
	// writing into a hijacked connection.
	dead bool
}

func (w *minWriteRateWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	if w.dead {
		w.mu.Unlock()
		return 0, fmt.Errorf("connection closed by slow-client monitor")
	}
	w.mu.Unlock()

	n, err := w.ResponseWriter.Write(data)
	if err != nil {
		return n, err
	}

	w.mu.Lock()
	w.bytesWritten += int64(n)
	w.lastWrite = time.Now()
	w.mu.Unlock()

	return n, nil
}

func (w *minWriteRateWriter) WriteString(s string) (int, error) {
	// M11: same dead-flag check as Write. gin (and json/html render helpers)
	// reach for io.WriteStringReader/WriteString on the hot path, so a
	// hijacked-and-closed connection could otherwise still be handed bytes.
	w.mu.Lock()
	if w.dead {
		w.mu.Unlock()
		return 0, fmt.Errorf("connection closed by slow-client monitor")
	}
	w.mu.Unlock()

	n, err := w.ResponseWriter.WriteString(s)
	if err != nil {
		return n, err
	}

	w.mu.Lock()
	w.bytesWritten += int64(n)
	w.lastWrite = time.Now()
	w.mu.Unlock()

	return n, err
}

// checkRate verifies the write rate is above the minimum threshold.
// Returns true if the rate is acceptable (or not enough time has passed
// for a meaningful measurement), false if it's too slow.
// Must be called with w.mu held.
func (w *minWriteRateWriter) checkRateLocked() bool {
	if w.minRate <= 0 {
		return true // rate checking disabled
	}

	now := time.Now()
	elapsed := now.Sub(w.lastCheck)
	if elapsed < 2*time.Second {
		// Not enough time has passed for a meaningful rate check
		return true
	}

	bytesPerSec := float64(w.bytesWritten) / elapsed.Seconds()
	w.bytesWritten = 0
	w.lastCheck = now

	// If data is flowing at or above the minimum rate, the connection is healthy
	return bytesPerSec >= float64(w.minRate)
}

// MinWriteRateMiddleware returns a Gin middleware that evicts stalled or
// trickle connections. A connection is terminated when, after the initial
// grace period (WriteTimeoutSec, default 30s), it either makes NO progress
// during a 3s check window (stalled) or sustains a rate below
// MinWriteRateBytes/sec (default 50 KB/s). Streams that are progressing
// above the floor — including slow mobile/WiFi downloads — are never killed,
// regardless of how long they run. The kill path hijacks and closes the
// connection; that is only acceptable for stalled/trickle streams (which
// carry nothing else), and only happens on true non-progress.
//
// The middleware wraps the ResponseWriter with rate tracking and uses a
// background goroutine to periodically check if data is flowing.
//
// During the grace period, handlers that haven't written any data yet are
// given a pass — they may be doing computation before producing output
// (e.g., directory scanning).
func MinWriteRateMiddleware(minRateBytesPerSec int, initialTimeout time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		if minRateBytesPerSec <= 0 {
			c.Next()
			return
		}

		now := time.Now()
		wrapper := &minWriteRateWriter{
			ResponseWriter: c.Writer,
			minRate:        minRateBytesPerSec,
			initialDelay:   initialTimeout,
			lastCheck:      now,
			startTime:      now,
		}
		c.Writer = wrapper

		// Start a goroutine that monitors write rate and terminates
		// connections that are too slow. The goroutine checks every 3 seconds
		// whether the average write rate since the last check is above the
		// minimum threshold.
		done := make(chan struct{})

		// Mark the wrapper as done as soon as the handler returns. The monitor
		// goroutine consults this flag before performing any post-handler
		// actions (like Hijack) so a late ticker fire after ServeHTTP has
		// finished becomes a no-op instead of panicking inside the stdlib.
		defer func() {
			wrapper.handlerDone.Store(true)
			close(done) // Ensure done is closed even if c.Next() panics
		}()

		go func() {
			ticker := time.NewTicker(3 * time.Second)
			defer ticker.Stop()

			for {
				select {
				case <-ticker.C:
					wrapper.mu.Lock()
					withinGrace := time.Since(wrapper.startTime) < initialTimeout
					noBytesYet := wrapper.bytesWritten == 0 && wrapper.lastWrite.IsZero()
					rateOk := wrapper.checkRateLocked()
					lastWrite := wrapper.lastWrite
					wrapper.mu.Unlock()
					// Read handlerDone atomically (outside mu) â€” the handler
					// goroutine sets it with no lock held, so it must be atomic
					// to avoid a data race with the monitor goroutine here.
					doneFlag := wrapper.handlerDone.Load()

					// If the handler has already returned, ServeHTTP is finished.
					// Any Hijack attempt now would panic in the stdlib, and the
					// server is already tearing down this connection, so just exit.
					if doneFlag {
						return
					}

					if withinGrace && noBytesYet {
						// Handler is still computing within the initial grace period.
						// Don't enforce the rate yet â€” give it time to produce output.
						continue
					}

					if !rateOk {
						// Client is downloading too slowly â€” abort the connection.
						wrapper.mu.Lock()
						elapsed := time.Since(wrapper.startTime)
						lastWriteAgo := time.Since(lastWrite)
						wrapper.mu.Unlock()
						// Re-check handlerDone atomically: the handler may have
						// completed between the first check and now. Hijacking a
						// finished ServeHTTP panics, so bail out.
						if wrapper.handlerDone.Load() {
							return
						}

						log.Printf("[RATE LIMIT] Terminating slow connection from %s: rate below %d bytes/sec (elapsed: %v, last write: %v ago)",
							c.ClientIP(), minRateBytesPerSec, elapsed, lastWriteAgo)

						// M11: mark the writer dead BEFORE hijacking so the
						// handler's next Write fails fast instead of writing
						// into a connection we are about to take over. Without
						// this, a handler mid-Write can race the Hijack and the
						// stdlib panics inside the handler goroutine ("response
						// Write on hijacked connection").
						wrapper.mu.Lock()
						wrapper.dead = true
						wrapper.mu.Unlock()

						// Close the underlying connection to immediately stop I/O.
						// Only the Hijack() call itself is recover-wrapped: the
						// stdlib panics with "Hijack called after ServeHTTP
						// finished" if ServeHTTP has completed between our last
						// doneFlag check and this call. conn.Close() is called
						// outside the recover so that any close-time panic
						// propagates instead of being masked (which could leak
						// the hijacked fd and hide a real defect).
						var hijackedConn net.Conn
						func() {
							defer func() {
								if r := recover(); r != nil {
									log.Printf("[RATE LIMIT] Suppressed post-handler Hijack panic for %s: %v",
										c.ClientIP(), r)
								}
							}()
							if hijacker, ok := wrapper.ResponseWriter.(http.Hijacker); ok {
								if conn, _, err := hijacker.Hijack(); err == nil {
									hijackedConn = conn
								}
							}
						}()
						if hijackedConn != nil {
							hijackedConn.Close()
						}
						// Fallback: just return from goroutine, handler will see broken pipe
						return
					}
				case <-c.Request.Context().Done():
					// Request was cancelled (client disconnected, handler finished, etc.)
					return
				case <-done:
					// Handler finished normally
					return
				}
			}
		}()

		c.Next()
	}
}

// ffmpegAvailable tracks whether ffmpeg and ffprobe were found on the system.
// When unavailable, video thumbnails fall back to a raw copy and image thumbnails
// use the Go imaging library with JPEG encoding instead of WebP.
var ffmpegAvailable bool

// M6: the RESOLVED absolute paths detected by detectFFmpeg. Previously the
// resolved paths were logged and thrown away, so every exec re-resolved the
// bare names via PATH: a ffmpeg that is not on PATH at all set
// ffmpegAvailable=true and then failed on every call (silent JPEG-only
// fallback while the logs claimed WebP), and the resolution could change
// between detection and invocation.
var (
	ffmpegBin  = "ffmpeg"
	ffprobeBin = "ffprobe"
)

// ffmpegTimeout bounds every ffprobe/ffmpeg invocation (H1). A crafted,
// corrupt, or network-stalled media input otherwise blocks the calling
// goroutine indefinitely — and the bucket-0 thumbnail queue has a single
// consumer, so ONE hung file stops all gallery thumbnails until restart.
const ffmpegTimeout = 60 * time.Second

// detectFFmpeg checks whether ffmpeg and ffprobe are available on the system.
// It searches PATH first, then common install directories on Windows/macOS/Linux.
func detectFFmpeg() {
	// Helper: try finding a binary by name on PATH, then in common locations.
	findBinary := func(name string) string {
		// Try PATH first
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
		// Common extra install locations
		var candidates []string
		if runtime.GOOS == "windows" {
			candidates = []string{
				`C:\ffmpeg\bin\` + name + `.exe`,
				`C:\ProgramData\ffmpeg\bin\` + name + `.exe`,
				`C:\Program Files\ffmpeg\bin\` + name + `.exe`,
				`C:\Program Files (x86)\ffmpeg\bin\` + name + `.exe`,
				filepath.Join(os.Getenv("USERPROFILE"), "ffmpeg", "bin", name+".exe"),
				filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "ffmpeg", "bin", name+".exe"),
			}
		} else {
			candidates = []string{
				"/usr/local/bin/" + name,
				"/usr/bin/" + name,
				"/opt/homebrew/bin/" + name,
			}
		}
		for _, c := range candidates {
			if _, err := os.Stat(c); err == nil {
				return c
			}
		}
		return ""
	}

	ffmpegPath := findBinary("ffmpeg")
	ffprobePath := findBinary("ffprobe")

	if ffmpegPath != "" && ffprobePath != "" {
		ffmpegAvailable = true
		ffmpegBin = ffmpegPath
		ffprobeBin = ffprobePath
		log.Printf("[FFMPEG] Detected ffmpeg=%s ffprobe=%s — video thumbnails and WebP output enabled", ffmpegPath, ffprobePath)
	} else {
		ffmpegAvailable = false
		log.Printf("[FFMPEG] ffmpeg/ffprobe not found â€” video thumbnails will use raw copy fallback, image thumbnails will use JPEG encoding")
		if ffmpegPath != "" {
			log.Printf("[FFMPEG]   ffmpeg found at: %s (but ffprobe missing)", ffmpegPath)
		}
		if ffprobePath != "" {
			log.Printf("[FFMPEG]   ffprobe found at: %s (but ffmpeg missing)", ffprobePath)
		}
	}
}

// ============================================================
// Dependency Check & Auto-Install
// ============================================================

type Dependency struct {
	Name        string
	Binaries    []string
	SearchPaths []string
	DownloadURL string
	InstallDir  string
	Required    bool
	Description string
	WindowsOnly bool
	IsArchive   bool
	ExtractGlob string
	RenameTo    string
}

func getDependencies(cfg *Config) []Dependency {
	deps := []Dependency{
		{
			Name:     "ffmpeg",
			Binaries: []string{"ffmpeg", "ffmpeg.exe"},
			SearchPaths: func() []string {
				if runtime.GOOS == "windows" {
					return []string{
						`C:\ffmpeg\bin\ffmpeg.exe`,
						`C:\ProgramData\ffmpeg\bin\ffmpeg.exe`,
						`C:\Program Files\ffmpeg\bin\ffmpeg.exe`,
						`C:\Program Files (x86)\ffmpeg\bin\ffmpeg.exe`,
						filepath.Join(os.Getenv("USERPROFILE"), "ffmpeg", "bin", "ffmpeg.exe"),
						filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "ffmpeg", "bin", "ffmpeg.exe"),
					}
				}
				return []string{"/usr/local/bin/ffmpeg", "/usr/bin/ffmpeg", "/opt/homebrew/bin/ffmpeg"}
			}(),
			DownloadURL: "https://www.gyan.dev/ffmpeg/builds/ffmpeg-release-essentials.zip",
			InstallDir:  "tools",
			Required:    false,
			Description: "Video thumbnail extraction and WebP output",
			WindowsOnly: true,
			IsArchive:   true,
			ExtractGlob: "bin/ffmpeg.exe",
		},
		{
			Name:     "ffprobe",
			Binaries: []string{"ffprobe", "ffprobe.exe"},
			SearchPaths: func() []string {
				if runtime.GOOS == "windows" {
					return []string{
						`C:\ffmpeg\bin\ffprobe.exe`,
						`C:\ProgramData\ffmpeg\bin\ffprobe.exe`,
						`C:\Program Files\ffmpeg\bin\ffprobe.exe`,
						`C:\Program Files (x86)\ffmpeg\bin\ffprobe.exe`,
						filepath.Join(os.Getenv("USERPROFILE"), "ffmpeg", "bin", "ffprobe.exe"),
						filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "ffmpeg", "bin", "ffprobe.exe"),
					}
				}
				return []string{"/usr/local/bin/ffprobe", "/usr/bin/ffprobe", "/opt/homebrew/bin/ffprobe"}
			}(),
			DownloadURL: "https://www.gyan.dev/ffmpeg/builds/ffmpeg-release-essentials.zip",
			InstallDir:  "tools",
			Required:    false,
			Description: "Video duration detection (bundled with ffmpeg)",
			WindowsOnly: true,
			IsArchive:   true,
			ExtractGlob: "bin/ffprobe.exe",
		},
	}

	if cfg.Gotify.Enabled {
		binaryPath := cfg.Gotify.BinaryPath
		if binaryPath == "" {
			binaryPath = "./tools/gotify-server.exe"
		}
		if !filepath.IsAbs(binaryPath) {
			binaryPath = resolveRelativeToExe(binaryPath)
		}
		gotifyBinaryName := filepath.Base(binaryPath)
		gotifiySearchPaths := []string{binaryPath}
		if runtime.GOOS == "windows" {
			gotifiySearchPaths = append(gotifiySearchPaths,
				`C:\gotify\gotify-server.exe`,
				filepath.Join(os.Getenv("USERPROFILE"), "gotify", "gotify-server.exe"),
			)
		}
		deps = append(deps, Dependency{
			Name:        "gotify-server",
			Binaries:    []string{gotifyBinaryName},
			SearchPaths: gotifiySearchPaths,
			DownloadURL: "https://github.com/gotify/server/releases/latest/download/gotify-windows-amd64.exe",
			InstallDir:  "tools",
			Required:    false,
			Description: "Push notifications for new manga chapters",
			WindowsOnly: true,
			IsArchive:   false,
			RenameTo:    "gotify-server.exe",
		})
	}

	return deps
}

func findDependencyBinary(dep Dependency) string {
	for _, name := range dep.Binaries {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	for _, p := range dep.SearchPaths {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	toolsDir := filepath.Join(exeRelativeBaseDir, dep.InstallDir)
	for _, name := range dep.Binaries {
		candidate := filepath.Join(toolsDir, name)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

func checkDependencies(cfg *Config) []Dependency {
	var missing []Dependency
	for _, dep := range getDependencies(cfg) {
		if dep.WindowsOnly && runtime.GOOS != "windows" {
			continue
		}
		path := findDependencyBinary(dep)
		if path != "" {
			log.Printf("[DEP] %s found at %s", dep.Name, path)
		} else {
			log.Printf("[DEP] %s not found â€” %s unavailable", dep.Name, dep.Description)
			missing = append(missing, dep)
		}
	}
	return missing
}

func promptInstall(dep Dependency, isDaemon bool) bool {
	if isDaemon {
		return false
	}
	if !isTerminal() {
		return false
	}
	fmt.Printf("[DEPENDENCY] %s not found. %s will be unavailable.\n", dep.Name, dep.Description)
	fmt.Printf("  Download and install to ./%s/ ? [Y/n]: ", dep.InstallDir)
	var response string
	fmt.Scanln(&response)
	response = strings.TrimSpace(strings.ToLower(response))
	return response == "" || response == "y" || response == "yes"
}

func isTerminal() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// Dependency download/extract bounds (L8). The URLs are fixed constants and the
// install is admin-approved, but a stalled CDN or a hostile/rotted archive
// should still fail with an error rather than hang or fill the disk.
const (
	downloadTimeout  = 15 * time.Minute
	maxDownloadBytes = 512 << 20 // 512 MiB
)

func downloadFile(url, destPath string) error {
	client := &http.Client{Timeout: downloadTimeout}
	resp, err := client.Get(url)
	if err != nil {
		return fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download failed: HTTP %d", resp.StatusCode)
	}

	total := resp.ContentLength
	if total > maxDownloadBytes {
		return fmt.Errorf("download refused: %s declares %d bytes (cap %d)", url, total, int64(maxDownloadBytes))
	}

	out, err := os.Create(destPath)
	if err != nil {
		return fmt.Errorf("create file failed: %w", err)
	}
	defer out.Close()

	buf := make([]byte, 32*1024)
	var downloaded int64
	lastPct := -1
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			written, writeErr := out.Write(buf[:n])
			if writeErr != nil {
				return fmt.Errorf("write failed: %w", writeErr)
			}
			if written != n {
				return fmt.Errorf("short write: wrote %d of %d bytes", written, n)
			}
			downloaded += int64(n)
			if downloaded > maxDownloadBytes {
				return fmt.Errorf("download refused after %d bytes (cap %d) — server sent more than declared", downloaded, int64(maxDownloadBytes))
			}
			if total > 0 {
				pct := int(float64(downloaded) / float64(total) * 100)
				if pct != lastPct && pct%10 == 0 {
					fmt.Printf("  %s: %d%%\n", filepath.Base(destPath), pct)
					lastPct = pct
				}
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fmt.Errorf("read failed: %w", readErr)
		}
	}

	if total > 0 {
		fmt.Printf("  %s: 100%%\n", filepath.Base(destPath))
	}
	return nil
}

// hasDotDotSegment reports whether any PATH COMPONENT is exactly ".." (L8). The
// previous guard rejected any name merely CONTAINING "..", which is both
// over-broad (a legitimate file named "a..b.exe") and not actually the
// invariant — only a ".." segment can ascend a directory.
func hasDotDotSegment(p string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(p), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func extractFromZip(zipPath, globPattern, destDir string) (string, error) {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", fmt.Errorf("open zip failed: %w", err)
	}
	defer r.Close()

	targetBase := filepath.Base(globPattern)
	// Resolve and clean the dest dir once so every candidate outPath can be
	// checked against it. Reject any archive entry that would escape destDir
	// (path traversal) before touching the filesystem.
	cleanDest := filepath.Clean(destDir)
	destFile := ""
	for _, f := range r.File {
		if f.FileInfo().IsDir() {
			continue
		}
		// Reject entries with ".." segments — a malicious archive
		// could place "../../bin/ffmpeg.exe" and escape the install dir even
		// if the basename matches the target. L8: component-wise check, not a
		// blanket "contains ..".
		if hasDotDotSegment(f.Name) {
			log.Printf("[DEP] Rejecting zip entry with path traversal segment: %q", f.Name)
			continue
		}
		zipBase := filepath.Base(f.Name)
		if zipBase != targetBase {
			continue
		}
		matched, matchErr := filepath.Match(globPattern, f.Name)
		if matchErr != nil || !matched {
			if strings.HasSuffix(f.Name, "/"+targetBase) || strings.HasSuffix(f.Name, "\\"+targetBase) {
				matched = true
			}
		}
		if !matched {
			if strings.Contains(f.Name, "/bin/"+targetBase) || strings.Contains(f.Name, "\\bin\\"+targetBase) {
				matched = true
			}
		}
		if matched {
			outPath := filepath.Join(destDir, targetBase)
			// Path-traversal guard: ensure the resolved output path stays
			// inside destDir. filepath.Join + filepath.Clean normalizes any
			// embedded ".."/"." so this catches attempts to escape via a
			// crafted targetBase or destDir. Compare with a separator suffix
			// so a destDir like "/a/b" doesn't falsely match "/a/bc".
			cleanOut := filepath.Clean(outPath)
			if cleanOut != cleanDest && !strings.HasPrefix(cleanOut+string(filepath.Separator), cleanDest+string(filepath.Separator)) {
				log.Printf("[DEP] Rejecting zip entry %q: resolved path %q escapes dest dir %q", f.Name, cleanOut, cleanDest)
				continue
			}
			if err := extractZipFile(f, outPath); err != nil {
				return "", fmt.Errorf("extract %s failed: %w", f.Name, err)
			}
			destFile = outPath
		}
	}
	if destFile == "" {
		return "", fmt.Errorf("no file matching %q found in archive", globPattern)
	}
	return destFile, nil
}

func extractZipFile(f *zip.File, destPath string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()

	// L8: bound the decompressed size. A zip entry's header can declare any
	// uncompressed size, and the copy below previously had no cap, so a small
	// archive could fill the disk ("zip bomb"). Check the declared size first
	// for a fast, clear rejection, and cap the actual read anyway.
	if f.UncompressedSize64 > uint64(maxDownloadBytes) {
		return fmt.Errorf("refusing zip entry %q: declares %d uncompressed bytes (cap %d)", f.Name, f.UncompressedSize64, int64(maxDownloadBytes))
	}
	declared := int64(f.UncompressedSize64)

	out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	defer out.Close()

	written, err := io.Copy(out, io.LimitReader(rc, maxDownloadBytes+1))
	if err != nil {
		os.Remove(destPath)
		return err
	}
	if written > maxDownloadBytes {
		os.Remove(destPath)
		return fmt.Errorf("refusing zip entry %q: expanded past %d bytes while extracting", f.Name, int64(maxDownloadBytes))
	}
	if declared > 0 && written < declared {
		os.Remove(destPath)
		return fmt.Errorf("zip entry %q truncated: wrote %d of %d declared bytes", f.Name, written, declared)
	}
	return nil
}

func checkAndInstallDependencies(cfg *Config, isDaemon bool) {
	missing := checkDependencies(cfg)
	if len(missing) == 0 {
		return
	}

	approved := make([]Dependency, 0, len(missing))
	for _, dep := range missing {
		if promptInstall(dep, isDaemon) {
			approved = append(approved, dep)
		} else {
			log.Printf("[DEP] Skipping %s installation", dep.Name)
		}
	}

	archiveCache := make(map[string]string)
	defer func() {
		for _, p := range archiveCache {
			os.Remove(p)
			os.RemoveAll(filepath.Dir(p))
		}
	}()

	for _, dep := range approved {
		if err := installDependencyWithCache(dep, archiveCache); err != nil {
			log.Printf("[DEP] Failed to install %s: %v", dep.Name, err)
		}
	}
}

func installDependencyWithCache(dep Dependency, archiveCache map[string]string) error {
	installDir := filepath.Join(exeRelativeBaseDir, dep.InstallDir)
	if err := os.MkdirAll(installDir, 0755); err != nil {
		return fmt.Errorf("create directory %s: %w", installDir, err)
	}

	if runtime.GOOS != "windows" {
		fmt.Printf("[DEP] %s: Auto-install is only available on Windows.\n", dep.Name)
		fmt.Printf("  Install manually: apt install ffmpeg / brew install ffmpeg\n")
		return fmt.Errorf("auto-install not supported on %s", runtime.GOOS)
	}

	if dep.IsArchive {
		archivePath, ok := archiveCache[dep.DownloadURL]
		if !ok {
			fmt.Printf("[DEP] Downloading %s...\n", dep.Name)
			tmpDir, err := os.MkdirTemp("", "mv-dep-*")
			if err != nil {
				return fmt.Errorf("create temp dir: %w", err)
			}
			archivePath = filepath.Join(tmpDir, "download.zip")
			if err := downloadFile(dep.DownloadURL, archivePath); err != nil {
				os.RemoveAll(tmpDir)
				return fmt.Errorf("download %s: %w", dep.Name, err)
			}
			archiveCache[dep.DownloadURL] = archivePath
		} else {
			fmt.Printf("[DEP] Using cached archive for %s...\n", dep.Name)
		}

		fmt.Printf("[DEP] Extracting %s...\n", dep.Name)
		_, err := extractFromZip(archivePath, dep.ExtractGlob, installDir)
		if err != nil {
			return fmt.Errorf("extract %s: %w", dep.Name, err)
		}

		path := findDependencyBinary(dep)
		if path == "" {
			return fmt.Errorf("%s installation completed but binary not found", dep.Name)
		}
		log.Printf("[DEP] %s installed successfully at %s", dep.Name, path)
		return nil
	}

	return installBinaryDep(dep, installDir)
}

func installBinaryDep(dep Dependency, installDir string) error {
	fmt.Printf("[DEP] Downloading %s...\n", dep.Name)

	downloadName := dep.RenameTo
	if downloadName == "" {
		downloadName = dep.Binaries[0]
	}
	destPath := filepath.Join(installDir, downloadName)
	if err := downloadFile(dep.DownloadURL, destPath); err != nil {
		return fmt.Errorf("download %s: %w", dep.Name, err)
	}

	path := findDependencyBinary(dep)
	if path == "" {
		return fmt.Errorf("%s installation completed but binary not found", dep.Name)
	}
	log.Printf("[DEP] %s installed successfully at %s", dep.Name, path)
	return nil
}

// isVideoFile returns true if the file extension indicates a video format.
func isVideoFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".mp4" || ext == ".webm" || ext == ".avi" || ext == ".mov" || ext == ".mkv"
}

// getVideoDuration uses ffprobe to get the duration of a video file in seconds.
// Returns 0 and an error if ffprobe is not available or fails.
func getVideoDuration(videoPath string) (float64, error) {
	if !ffmpegAvailable {
		return 0, fmt.Errorf("ffprobe not available")
	}

	// H1: every ffprobe/ffmpeg call gets a context timeout — ffprobe can hang
	// indefinitely on a corrupt or network-stalled input, and this runs on the
	// single-consumer thumbnail queue.
	ctx, cancel := context.WithTimeout(context.Background(), ffmpegTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, ffprobeBin,
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		"-i", videoPath,
	)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return 0, fmt.Errorf("ffprobe timed out after %s for %s", ffmpegTimeout, videoPath)
		}
		return 0, fmt.Errorf("ffprobe failed: %w, stderr: %s", err, stderr.String())
	}

	durationStr := strings.TrimSpace(stdout.String())
	if durationStr == "" || durationStr == "N/A" {
		return 0, fmt.Errorf("ffprobe returned no duration for %s", videoPath)
	}

	duration, err := strconv.ParseFloat(durationStr, 64)
	if err != nil {
		return 0, fmt.Errorf("parse duration %q: %w", durationStr, err)
	}

	return duration, nil
}

// extractVideoFrame extracts a single frame from a video file at the specified
// timestamp (in seconds) and writes it to outputPath as a JPEG image.
func extractVideoFrame(videoPath string, timestamp float64, outputPath string) error {
	if !ffmpegAvailable {
		return fmt.Errorf("ffmpeg not available")
	}

	// Format timestamp as HH:MM:SS.mmm for ffmpeg
	hours := int(timestamp / 3600)
	minutes := int((timestamp - float64(hours)*3600) / 60)
	seconds := timestamp - float64(hours)*3600 - float64(minutes)*60
	seekStr := fmt.Sprintf("%02d:%02d:%06.3f", hours, minutes, seconds)

	ctx, cancel := context.WithTimeout(context.Background(), ffmpegTimeout)
	defer cancel()

	// H1: bounded (see getVideoDuration) — this runs on the single-consumer
	// bucket-0 thumbnail worker, so one hung file wedges every thumbnail.
	cmd := exec.CommandContext(ctx, ffmpegBin,
		"-ss", seekStr, // Seek to timestamp
		"-i", videoPath, // Input file
		"-vframes", "1", // Extract 1 frame
		"-q:v", "2", // High quality JPEG
		"-y",       // Overwrite output
		"-nostdin", // No stdin interaction
		outputPath,
	)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			os.Remove(outputPath)
			return fmt.Errorf("ffmpeg frame extraction timed out after %s for %s", ffmpegTimeout, videoPath)
		}
		return fmt.Errorf("ffmpeg frame extraction failed: %w, stderr: %s", err, stderr.String())
	}

	// Verify output file exists and has content
	info, err := os.Stat(outputPath)
	if err != nil {
		return fmt.Errorf("ffmpeg output file missing: %w", err)
	}
	if info.Size() == 0 {
		os.Remove(outputPath)
		return fmt.Errorf("ffmpeg produced empty output for %s at %s", videoPath, seekStr)
	}

	return nil
}

// convertToWebP uses ffmpeg to convert an input image file to WebP format at
// the specified output path. If ffmpeg is not available or the conversion fails,
// it falls back to using the Go imaging library to produce a JPEG thumbnail.
func convertToWebP(inputPath, outputPath string) error {
	if !ffmpegAvailable {
		return fmt.Errorf("ffmpeg not available â€” use JPEG fallback")
	}

	// M3: ffmpeg writes to a scratch file in the destination directory and is
	// renamed into place only on success. ffmpeg used to write the final path
	// directly, so a concurrent reader could serve a half-written WebP, and a
	// timeout/crash mid-encode left a plausible-looking truncated file that
	// CheckCache then treated as a hit — permanently.
	tmpPath := cacheTempPath(outputPath)
	ctx, cancel := context.WithTimeout(context.Background(), ffmpegTimeout)
	defer cancel()

	// H1: bounded (see getVideoDuration).
	cmd := exec.CommandContext(ctx, ffmpegBin,
		"-i", inputPath,
		"-y",              // Overwrite output
		"-nostdin",        // No stdin interaction
		"-c:v", "libwebp", // Use libwebp encoder explicitly
		"-lossless", "0",        // Lossy mode for smaller files
		"-compression_level", "4", // Good quality/speed tradeoff (0-6)
		"-q:v", "80", // Quality factor (0-100, higher = better)
		tmpPath)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		os.Remove(tmpPath)
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("ffmpeg WebP conversion timed out after %s", ffmpegTimeout)
		}
		return fmt.Errorf("ffmpeg WebP conversion failed: %w, stderr: %s", err, stderr.String())
	}

	return publishCacheFile(tmpPath, outputPath)
}

// ffmpegThumbFromUndecodable transcodes an image that Go's imaging stack
// could not decode (odd JPEG subsampling, unknown-but-ffmpegs-decodable
// formats) straight to a thumbnail. Output format is inferred by ffmpeg
// from outputPath's extension, so the caller MUST pass a real cache path
// (.webp/.jpg), never a ".ph" placeholder path. Scales down to the given
// max dimensions without upscaling. Stderr is truncated because a banner
// dump per corrupt file spams the log.
func ffmpegThumbFromUndecodable(inputPath, outputPath string, maxWidth, maxHeight int) error {
	if !ffmpegAvailable {
		return fmt.Errorf("ffmpeg not available")
	}

	var args []string
	if maxWidth > 0 || maxHeight > 0 {
		w, h := "-1", "-1"
		if maxWidth > 0 {
			w = strconv.Itoa(maxWidth)
		}
		if maxHeight > 0 {
			h = strconv.Itoa(maxHeight)
		}
		// force_original_aspect_ratio=decrease: never upscales beyond the
		// source, keeps the aspect ratio for whichever dim was left "-1".
		args = append(args, "-vf",
			fmt.Sprintf("scale=%s:%s:force_original_aspect_ratio=decrease", w, h))
	}

	cmdArgs := append([]string{
		"-i", inputPath,
		"-y",             // Overwrite output
		"-nostdin",       // No stdin interaction
		"-frames:v", "1", // Still image: one frame
		"-an",            // No audio
	}, args...)
	// M3 + H1: scratch output renamed on success, and bounded — the caller is
	// the single-consumer thumbnail worker (or one of the 5 responsive
	// workers), and ffmpeg on a hostile input can hang indefinitely.
	tmpPath := cacheTempPath(outputPath)
	ctx, cancel := context.WithTimeout(context.Background(), ffmpegTimeout)
	defer cancel()

	cmdArgs = append(cmdArgs,
		"-c:v", "libwebp", // Use libwebp encoder explicitly
		"-lossless", "0",          // Lossy mode for smaller files
		"-compression_level", "4", // Good quality/speed tradeoff (0-6)
		"-q:v", "80", // Quality factor (0-100, higher = better)
		tmpPath)
	cmd := exec.CommandContext(ctx, ffmpegBin, cmdArgs...)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		// ffmpeg -y creates the output file before it fails; a 0-byte
		// leftover would poison CheckCache into "serving" an empty thumb.
		os.Remove(tmpPath)
		tail := strings.TrimSpace(stderr.String())
		if len(tail) > 300 {
			tail = tail[len(tail)-300:]
		}
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("ffmpeg thumbnail timed out after %s", ffmpegTimeout)
		}
		return fmt.Errorf("ffmpeg thumbnail failed: %w, stderr: %s", err, tail)
	}

	return publishCacheFile(tmpPath, outputPath)
}

// ============================================================
// Thumbnail Pool (Async Generation)
// ============================================================

// streamDecodeSem caps how many streamResponsiveImage decodes+resizes run
// concurrently. Each decode fully materializes the source image (tens of MB
// for tall manga strips; the WebP clamp path holds a second copy), so this
// bounds the path's transient memory regardless of how many connection slots
// are active. Streaming itself is not gated â€” only the CPU/RAM-heavy segment.
var streamDecodeSem = make(chan struct{}, 3)

type ThumbnailJob struct {
	OriginalPath string
	Section      string
	Width        int // Target width for responsive images
	Height       int // Target height for responsive images
	Bucket       int // Size bucket (calculated from min(width, height))
	Result       chan ThumbnailResult
}

type ThumbnailResult struct {
	Path    string
	Size    int64
	Error   error
	Latency time.Duration
	Bucket  int // The bucket size used
}

type ResponsiveCacheKey struct {
	Path   string
	Bucket int
}

type OrphanedThumbnail struct {
	CachePath string    `json:"cache_path"`
	Size      int64     `json:"size"`
	ModTime   time.Time `json:"mod_time"`
}

type ThumbnailAuditResult struct {
	Section      string              `json:"section"`
	Total        int                 `json:"total"`
	Generated    int                 `json:"generated"`
	Missing      int                 `json:"missing"`
	Failed       int                 `json:"failed"`
	Orphaned     int                 `json:"orphaned"`
	Orphans      []OrphanedThumbnail `json:"orphans,omitempty"`
	MissingFiles []MediaFile         `json:"missing_files,omitempty"`
}

// /thumbnails/status audit cache — the audit is expensive (3 stats per file
// + full cache walk + all-sections keep set), so the handler serves the last
// completed result and refreshes in the background (see the handler).
const thumbStatusTTL = 60 * time.Second

type thumbStatusEntry struct {
	result ThumbnailAuditResult
	at     time.Time
}

var (
	thumbStatusMu    sync.Mutex
	thumbStatusCache = map[string]thumbStatusEntry{}
	thumbStatusBusy  = map[string]bool{}
)

// computeThumbStatus runs the expensive full audit; callers decide whether it
// happens inline (first poll) or in a refresh goroutine (later polls).
func computeThumbStatus(section string, db *InMemoryDB) ThumbnailAuditResult {
	result, _ := thumbnailPool.AuditSection(section, db)
	// Orphan detection uses the ALL-sections keep set (single shared cache
	// namespace). A per-section keep set wrongly reports every other
	// section's thumbs as orphans - the bogus "116k orphans" count. Report
	// a capped sample; the count stays exact.
	orphans := thumbnailPool.FindOrphans(section, db, buildAllSectionsKeepSet(db))
	result.Orphaned = len(orphans)
	if len(orphans) > 100 {
		result.Orphans = orphans[:100]
	} else {
		result.Orphans = orphans
	}
	return result
}

type ThumbnailPool struct {
	queue        chan ThumbnailJob // responsive-bucket jobs (remaining workers)
	thumbQueue   chan ThumbnailJob // bucket-0 thumbnail jobs (dedicated worker subset)
	workers      int
	cacheDir     string
	cacheHits    atomic.Uint64
	cacheMiss    atomic.Uint64
	wg           sync.WaitGroup
	shuttingDown atomic.Bool

	// stopOnce makes Stop idempotent (H5): main() defers thumbnailPool.Stop()
	// and the graceful-shutdown path calls it explicitly, so without this the
	// second close of tp.queue panics with "close of closed channel" on every
	// shutdown (exit code 2, plus a crash dialog in tray mode).
	stopOnce sync.Once

	// stopMu closes the Submit-vs-Stop window (L2): a submit that has already
	// passed the shuttingDown check but has not yet sent would otherwise race
	// with close(queue) → send on closed channel. Submits take the read lock;
	// Stop takes the write lock before closing.
	stopMu sync.RWMutex

	// queuedMu guards queuedJobs, which enables cheap dedup: TrySubmit skips
	// enqueueing a job whose section|path|bucket key is already queued. This
	// prevents a fast gallery scroll from stacking hundreds of duplicate jobs
	// (memory-cheap per job, but each one later holds a fully decoded original
	// in a worker). Keys are removed by the worker as the job starts running.
	queuedMu   sync.Mutex
	queuedJobs map[string]bool
}

var thumbnailPool *ThumbnailPool

// orphanCullMu serializes manual orphan culls so two "Cull Orphans" presses
// can't stack hundreds of thousands of concurrent deletes.
var orphanCullMu sync.Mutex

func NewThumbnailPool(workers int, cacheDir string) *ThumbnailPool {
	if workers <= 0 {
		workers = 5
	}
	// Two queues partition the workers: the bucket-0 thumbnail tier gets at
	// least 2 workers, the rest consume responsive-bucket jobs. This keeps a
	// flood of responsive jobs from starving thumbnails and caps how many
	// huge originals the thumbnail tier decodes at once.
	tp := &ThumbnailPool{
		queue:      make(chan ThumbnailJob, 1000),
		thumbQueue: make(chan ThumbnailJob, 1000),
		workers:    workers,
		cacheDir:   cacheDir,
		queuedJobs: make(map[string]bool),
	}
	tp.Start()
	return tp
}

func (tp *ThumbnailPool) Start() {
	// Two queues partition the workers: the bucket-0 thumbnail tier gets at
	// least 2 workers (half the pool), the rest serve responsive-bucket jobs.
	// This keeps a flood of responsive jobs from starving thumbnails, caps how
	// many huge originals the thumbnail tier decodes at once, AND keeps a
	// single slow decode (ffmpeg rescue, video probe, dead SMB mount) from
	// serializing every gallery page behind one worker — with a cold cache a
	// 50-image page at >2s per thumb means every request exceeds the 2s poll
	// window and the client falls into 202 retry churn.
	thumbWorkers := tp.workers / 2
	if thumbWorkers < 2 {
		thumbWorkers = 2
	}
	if tp.workers <= 2 {
		thumbWorkers = 1 // degenerate config: at workers==2 this keeps 1 thumb + 1 responsive worker; at workers==1 the lone worker can only serve the thumbnail queue
	}
	if thumbWorkers > tp.workers {
		thumbWorkers = tp.workers
	}
	for i := 0; i < thumbWorkers; i++ {
		tp.wg.Add(1)
		go tp.thumbWorker()
	}
	for i := thumbWorkers; i < tp.workers; i++ {
		tp.wg.Add(1)
		go tp.worker(i)
	}
}

func (tp *ThumbnailPool) worker(id int) {
	tp.runWorker(tp.queue)
}

func (tp *ThumbnailPool) thumbWorker() {
	tp.runWorker(tp.thumbQueue)
}

func (tp *ThumbnailPool) runWorker(queue chan ThumbnailJob) {
	defer tp.wg.Done()
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[WORKER PANIC] Worker recovered from panic: %v\n%s", r, debug.Stack())
			// Respawn: without this, one panicked job permanently kills this
			// worker — with a single worker per queue, one bad file then
			// 202s every queued thumbnail until restart (the reported
			// "some thumbnails never generate"). The respawned worker
			// balances its own wg.Done against this Add, keeping Wait()
			// correct.
			tp.wg.Add(1)
			go tp.runWorker(queue)
		}
	}()
	for job := range queue {
		start := time.Now()
		path, size, err := tp.generateThumbnail(job)
		// Release the dedup key only after generation finishes (success or
		// failure) so requests arriving while the job runs are also deduped â€”
		// otherwise a slow generation window would keep re-queueing copies.
		tp.queuedMu.Lock()
		delete(tp.queuedJobs, job.poolKey())
		tp.queuedMu.Unlock()

		job.Result <- ThumbnailResult{
			Path:    path,
			Size:    size,
			Error:   err,
			Latency: time.Since(start),
			Bucket:  job.Bucket,
		}
	}
}

func (job *ThumbnailJob) poolKey() string {
	return job.Section + "|" + job.OriginalPath + "|" + strconv.Itoa(job.Bucket)
}

// enqueue is the single choke point for handing a job to a queue, so it is
// also where the shutdown race is guarded (L2): the shuttingDown check and the
// non-blocking send happen under stopMu.RLock, which Stop holds exclusively
// when it closes the queues.
func (tp *ThumbnailPool) enqueue(job ThumbnailJob, queue chan ThumbnailJob) error {
	tp.stopMu.RLock()
	if tp.shuttingDown.Load() {
		tp.stopMu.RUnlock()
		return fmt.Errorf("thumbnail pool shutting down")
	}
	select {
	case queue <- job:
		tp.stopMu.RUnlock()
		debugLog("Thumbnail job queued: %s (bucket: %d)", job.OriginalPath, job.Bucket)
		return nil
	default:
		tp.stopMu.RUnlock()
		return fmt.Errorf("thumbnail queue full")
	}
}

func (tp *ThumbnailPool) Submit(job ThumbnailJob) {
	if tp.shuttingDown.Load() {
		job.Result <- ThumbnailResult{Error: fmt.Errorf("thumbnail pool shutting down")}
		return
	}
	if err := tp.enqueue(job, tp.queueFor(job)); err != nil {
		job.Result <- ThumbnailResult{Error: err}
	}
}

// TrySubmit enqueues a job without ever blocking or erroring the caller's
// channel; used by deferred (stale-while-revalidate) handlers where a full
// queue or shutdown just means background generation is skipped. Jobs whose
// section|path|bucket key is already queued are dropped silently â€” the
// in-flight copy will produce the cached file either way.
func (tp *ThumbnailPool) TrySubmit(job ThumbnailJob) error {
	if tp.shuttingDown.Load() {
		return fmt.Errorf("thumbnail pool shutting down")
	}
	key := job.poolKey()
	tp.queuedMu.Lock()
	if tp.queuedJobs[key] {
		tp.queuedMu.Unlock()
		return nil
	}
	tp.queuedJobs[key] = true
	tp.queuedMu.Unlock()

	if err := tp.enqueue(job, tp.queueFor(job)); err != nil {
		tp.queuedMu.Lock()
		delete(tp.queuedJobs, key)
		tp.queuedMu.Unlock()
		return err
	}
	return nil
}

func (tp *ThumbnailPool) queueFor(job ThumbnailJob) chan ThumbnailJob {
	if job.Bucket == 0 {
		return tp.thumbQueue
	}
	return tp.queue
}

func (tp *ThumbnailPool) Stop() {
	tp.stopOnce.Do(func() {
		tp.shuttingDown.Store(true)
		// L2: exclusive with the submits' RLock, so nothing is mid-send when
		// the queues close. Release before wg.Wait() — a worker that is still
		// draining may itself enqueue, and would otherwise block here.
		tp.stopMu.Lock()
		close(tp.queue)
		close(tp.thumbQueue)
		tp.stopMu.Unlock()
	})
	tp.wg.Wait()
}

// writePlaceholderThumb writes a small gray "broken image" thumbnail into
// the thumbnail cache for an undecodable source. CheckCache then hits for
// this path, so undecodable images stop churning generation retries and the
// UI shows a stable placeholder. Saved directly as JPEG: the ".ph"
// placeholder path is not a format ffmpeg can infer an output muxer from
// ("Unable to choose an output format ... .webp.ph" — every attempt was a
// guaranteed ffmpeg failure + banner dump), and a flat 240x320 tile gains
// nothing from a WebP transcode anyway. Gin's c.File content-sniffing
// serves the JPEG bytes correctly despite the .ph extension.
func (tp *ThumbnailPool) writePlaceholderThumb(cachePath string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(cachePath), 0750); err != nil {
		return "", err
	}
	ph := image.NewNRGBA(image.Rect(0, 0, 240, 320))
	for y := 0; y < ph.Bounds().Dy(); y++ {
		for x := 0; x < ph.Bounds().Dx(); x++ {
			ph.Set(x, y, color.NRGBA{R: 34, G: 34, B: 38, A: 255})
		}
	}
	// Red diagonal slash so the placeholder reads as "broken" at a glance.
	for i := 0; i < 320; i++ {
		x := i * 240 / 320
		ph.Set(x, i, color.NRGBA{R: 211, G: 47, B: 47, A: 255})
	}
	// Encode JPEG EXPLICITLY: the ".ph" extension has no format imaging.Save
	// recognizes, so going through it silently failed every placeholder write
	// ("unknown image format") — undecodable sources never got their
	// placeholder and churned retries forever.
	//
	// M3: encode into a scratch file and rename, so a reader never sees a
	// half-written placeholder and a failure can't leave an empty ".ph".
	tmpPath := cacheTempPath(cachePath)
	f, err := os.Create(tmpPath)
	if err != nil {
		return "", err
	}
	if encErr := jpeg.Encode(f, ph, &jpeg.Options{Quality: 80}); encErr != nil {
		f.Close()
		os.Remove(tmpPath)
		return "", fmt.Errorf("failed to save placeholder thumbnail: %w", encErr)
	}
	if closeErr := f.Close(); closeErr != nil {
		os.Remove(tmpPath)
		return "", closeErr
	}
	if err := publishCacheFile(tmpPath, cachePath); err != nil {
		return "", err
	}
	return cachePath, nil
}

// thumbnailKey is THE cache-key hash for one source: 16 hex chars over
// section + normalized relative path.
//
// H4: the section must be part of the key. Two sections can hold the same
// relative path (e.g. "x.jpg" in both images and h-manga), and /api/thumbnail's
// gate lets ?section=manga through anonymously — with a path-only key, a
// thumbnail generated for the gated section was served to an anonymous request
// that merely named a public section. AuditSection, FindOrphans and
// buildAllSectionsKeepSet all compute keep-sets, and they MUST use this
// function: if the key changes anywhere, the others have to change with it or
// every cache file is judged an orphan and culled.
func thumbnailKey(section, relPath string) string {
	// Normalize path separators to forward slashes before hashing so cache keys
	// are consistent regardless of whether paths came from the DB (forward
	// slashes) or from SanitizePath/filepath.Clean (backslashes on Windows).
	normalizedPath := filepath.ToSlash(relPath)
	hash := sha256.Sum256([]byte(section + "\x00" + normalizedPath))
	return hex.EncodeToString(hash[:])[:16]
}

// cacheTmpSeq keeps scratch file names unique so two workers touching the same
// key never share a scratch path.
var cacheTmpSeq atomic.Uint64

// cacheTempPath returns a unique scratch path in dest's own directory that
// KEEPS dest's extension — the imaging library (and ffmpeg's muxer selection)
// infer the output format from it, so a plain ".tmp" suffix would break
// encoding, and writing in the same directory is what makes the rename atomic.
func cacheTempPath(dest string) string {
	ext := filepath.Ext(dest)
	base := strings.TrimSuffix(dest, ext)
	return fmt.Sprintf("%s.tmp%d-%d%s", base, os.Getpid(), cacheTmpSeq.Add(1), ext)
}

// publishCacheFile atomically moves a fully written scratch file onto a cache
// path (M3), rejecting empty files. Every thumbnail writer must end with this:
// os.Rename within a directory is atomic on both Windows
// (MoveFileEx/MOVEFILE_REPLACE_EXISTING) and POSIX, so readers never observe a
// half-written image and a crash mid-encode cannot poison the entry.
func publishCacheFile(tmpPath, dest string) error {
	info, err := os.Stat(tmpPath)
	if err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("thumbnail scratch file missing before publish: %w", err)
	}
	if info.Size() == 0 {
		os.Remove(tmpPath)
		return fmt.Errorf("encoder produced empty thumbnail")
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return nil
}

// saveToCache encodes an image to a thumbnail cache path atomically (M3).
// imaging.Save writes its destination directly; used bare, a concurrent reader
// could serve a half-written file and any failure left junk at the cache path.
func saveToCache(dst image.Image, cachePath string, opts ...imaging.EncodeOption) error {
	tmp := cacheTempPath(cachePath)
	if err := imaging.Save(dst, tmp, opts...); err != nil {
		os.Remove(tmp)
		return err
	}
	return publishCacheFile(tmp, cachePath)
}

// sizeOrZero stats a file that was just written, without nil-dereferencing if
// it vanished in between (L4). Returning 0 keeps the job result on the happy
// path instead of panicking the worker and leaving the caller waiting the full
// generation timeout for a thumbnail that actually exists.
func sizeOrZero(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// maxDecodePixels caps the source pixel count the thumbnail and responsive
// streaming paths will decode (M1). image/jpeg, image/png, image/gif and
// golang.org/x/image/webp all materialize the whole image (≈4 bytes/pixel), so
// a 60k×60k PNG is ~14 GB of NRGBA — a decompression bomb. Five thumbnail
// workers plus three streaming decoders can each be handed one, which takes the
// process down on a LAN box with no authentication required. 50 MP (≈200 MB per
// decode) is far above any real photo/manga page while bounding the worst case.
const maxDecodePixels = 50_000_000

// checkDecodeSize rejects a source whose header declares an unreasonable size,
// BEFORE any pixel data is allocated — image.DecodeConfig reads only the
// header. Formats the registry doesn't know (and unreadable/truncated headers)
// pass through so the real decoder produces the error it already produces.
func checkDecodeSize(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return nil // unknown format / short header: imaging.Open reports it
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return fmt.Errorf("invalid image dimensions %dx%d", cfg.Width, cfg.Height)
	}
	pixels := int64(cfg.Width) * int64(cfg.Height)
	if pixels > maxDecodePixels {
		return fmt.Errorf("image too large to decode: %dx%d (%d pixels, cap %d)", cfg.Width, cfg.Height, pixels, int64(maxDecodePixels))
	}
	return nil
}

// GetCachePath returns the cache path for a thumbnail or responsive image.
// For thumbnails (bucket 0), all output is in WebP format (.webp extension).
// For responsive images (bucket > 0), the original extension is preserved
// (WebP source files use .jpg since the Go imaging library doesn't encode WebP).
func (tp *ThumbnailPool) GetCachePath(section, relPath string, bucket int) string {
	hashStr := thumbnailKey(section, relPath)

	if bucket > 0 {
		// Responsive cache structure â€” preserve original extension
		ext := filepath.Ext(filepath.ToSlash(relPath))
		if strings.ToLower(ext) == ".webp" {
			ext = ".jpg"
		}
		return filepath.Join(tp.cacheDir, "responsive", strconv.Itoa(bucket), hashStr+ext)
	}

	// Thumbnail (bucket 0) â€” always WebP format for smaller file sizes
	return filepath.Join(tp.cacheDir, hashStr+".webp")
}

// placeholderCachePath is where undecodable sources' broken-image thumbs are
// stored — the SAME directory but with a ".ph" infix. Keeping placeholders at
// a distinct path lets the request path RETRY real generation for
// placeholder-cached files (self-healing for transient failures like
// download-time file locks) without the bulk audit ever re-queuing them.
func (tp *ThumbnailPool) placeholderCachePath(section, relPath string) string {
	return tp.GetCachePath(section, relPath, 0) + ".ph"
}

// isPlaceholderCached reports whether a broken-image placeholder exists for
// this source (and no real thumb does — callers check the real path first).
// A 0-byte file (crash mid-write) does not count.
func (tp *ThumbnailPool) isPlaceholderCached(section, relPath string) bool {
	info, err := os.Stat(tp.placeholderCachePath(section, relPath))
	return err == nil && info.Size() > 0
}

// CheckCache checks if a cached responsive image exists for the exact requested bucket.
// Returns (cachePath, bucket, true) on exact hit, or ("", 0, false) on miss.
// Does NOT fall back to smaller buckets â€” a much smaller cached image looks worse
// than generating the correct size on-the-fly, and the size mismatch causes
// Content-Length discrepancies between HEAD and GET responses.
func (tp *ThumbnailPool) CheckCache(section, relPath string, bucket int) (string, int, bool) {
	if bucket == 0 {
		// Thumbnail tier — check WebP path first (current), then alternative
		// paths. A 0-byte file (ffmpeg's -y leaves one when it fails) is a
		// MISS, not a hit: serving an empty thumbnail poisons the cache.
		cachePath := tp.GetCachePath(section, relPath, 0)
		if info, err := os.Stat(cachePath); err == nil && info.Size() > 0 {
			tp.cacheHits.Add(1)
			return cachePath, 0, true
		}
		// Fallback: check legacy JPEG thumbnail (before WebP migration)
		legacyPath := strings.TrimSuffix(cachePath, ".webp") + ".jpg"
		if info, err := os.Stat(legacyPath); err == nil && info.Size() > 0 {
			tp.cacheHits.Add(1)
			return legacyPath, 0, true
		}
	} else {
		// Responsive tier — only exact match, no fallbacks
		cachePath := tp.GetCachePath(section, relPath, bucket)
		if info, err := os.Stat(cachePath); err == nil && info.Size() > 0 {
			tp.cacheHits.Add(1)
			return cachePath, bucket, true
		}
	}

	tp.cacheMiss.Add(1)
	return "", 0, false
}

func (tp *ThumbnailPool) AuditSection(section string, db *InMemoryDB) (ThumbnailAuditResult, map[string]bool) {
	db.mu.RLock()

	result := ThumbnailAuditResult{
		Section: section,
	}

	paths, ok := db.filesBySection[section]
	if !ok {
		db.mu.RUnlock()
		return result, nil
	}

	type fileEntry struct {
		path string
		file MediaFile
	}

	var entries []fileEntry
	for path := range paths {
		if f, exists := db.files[path]; exists {
			entries = append(entries, fileEntry{path: path, file: f})
		}
	}
	db.mu.RUnlock()

	hashSet := make(map[string]bool, len(entries))
	result.Total = len(paths)

	for _, e := range entries {
		hashSet[thumbnailKey(e.file.Section, e.path)] = true

		cachePath := tp.GetCachePath(e.file.Section, e.path, 0)
		found := false
		if _, err := os.Stat(cachePath); err == nil {
			found = true
		}
		if !found {
			legacyPath := strings.TrimSuffix(cachePath, ".webp") + ".jpg"
			if _, err := os.Stat(legacyPath); err == nil {
				found = true
			}
		}
		// A cached broken-image placeholder counts as present: bulk
		// generation must not re-queue undecodable files on every scan.
		// The on-demand request path handles retry/regeneration instead.
		if !found && tp.isPlaceholderCached(e.file.Section, e.path) {
			found = true
		}

		if found {
			result.Generated++
		} else {
			ext := strings.ToLower(filepath.Ext(e.path))
			if (isVideoFile(e.path) || ext == ".gif") && !ffmpegAvailable {
				result.Failed++
			} else {
				result.Missing++
				result.MissingFiles = append(result.MissingFiles, e.file)
			}
		}
	}

	return result, hashSet
}

func (tp *ThumbnailPool) FindOrphans(section string, db *InMemoryDB, hashSet ...map[string]bool) []OrphanedThumbnail {
	var hs map[string]bool
	if len(hashSet) > 0 && hashSet[0] != nil {
		hs = hashSet[0]
	} else {
		db.mu.RLock()
		hs = make(map[string]bool)
		if paths, ok := db.filesBySection[section]; ok {
			for path := range paths {
				hs[thumbnailKey(section, path)] = true
			}
		}
		db.mu.RUnlock()
	}

	var orphans []OrphanedThumbnail

	entries, err := os.ReadDir(tp.cacheDir)
	if err != nil {
		return orphans
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		name := entry.Name()
		ext := strings.ToLower(filepath.Ext(name))
		// ".ph" placeholder sidecars are culled like any other entry (L3):
		// they used to be skipped entirely, so placeholders for deleted
		// sources accumulated forever and never counted against the size cap.
		if ext != ".webp" && ext != ".jpg" && ext != ".ph" {
			continue
		}

		// A placeholder is "<key>.webp.ph" — strip both infixes to recover the
		// cache key that AuditSection/buildAllSectionsKeepSet produce.
		hashPrefix := strings.TrimSuffix(name, filepath.Ext(name))
		if ext == ".ph" {
			hashPrefix = strings.TrimSuffix(hashPrefix, ".webp")
		}
		hashPrefix = strings.TrimSuffix(hashPrefix, filepath.Ext(hashPrefix))
		if len(hashPrefix) != 16 {
			continue
		}

		if hs[hashPrefix] {
			continue
		}

		info, err := entry.Info()
		if err != nil {
			continue
		}

		orphans = append(orphans, OrphanedThumbnail{
			CachePath: filepath.Join(tp.cacheDir, name),
			Size:      info.Size(),
			ModTime:   info.ModTime(),
		})
	}

	return orphans
}

func (tp *ThumbnailPool) CullOrphans(orphans []OrphanedThumbnail) (int, error) {
	deleted := 0
	var firstErr error
	for _, orphan := range orphans {
		if err := os.Remove(orphan.CachePath); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		deleted++
	}
	return deleted, firstErr
}

// cacheCapBytes bounds the thumbnail disk cache. When the cache exceeds this,
// the oldest files are deleted until it fits. 2GB is generous for a
// handful-of-clients server while keeping disk usage predictable.
const cacheCapBytes = 2 << 30 // 2 GiB

// buildAllSectionsKeepSet returns the hash keep-set covering EVERY indexed
// page across all configured sections. Cache culls must use this — building
// the set from a single section (previously SectionImages only) made every
// manga/h-manga series, book, and artist cover thumbnail look like an
// orphan, and the periodic cull deleted them on each rescan cycle.
func buildAllSectionsKeepSet(db *InMemoryDB) map[string]bool {
	hs := make(map[string]bool)
	db.mu.RLock()
	defer db.mu.RUnlock()
	for section, paths := range db.filesBySection {
		for path := range paths {
			hs[thumbnailKey(section, path)] = true
		}
	}
	return hs
}

// CullDeletedSources removes bucket-0 thumbnails whose source file is no
// longer in the DB (deleted or moved). Called on every periodic rescan so the
// cache self-cleans instead of growing forever. The keep-set covers ALL
// sections - manga/h-manga cover thumbs share the cache directory and were
// being culled as orphans when only the images section was consulted.
//
// Guards (each prevents a catastrophic full-cache wipe):
//   - Skips while ANY section is mid-scan: a scan transiently empties a
//     section's file set (ClearSection before a manga rescan), and culling
//     against that half-known keep-set would delete the other sections'
//     in-use thumbnails.
//   - An empty keep-set means "we don't know what's live", not "nothing is
//     live" - treating it as the latter would delete the entire cache.
func (tp *ThumbnailPool) CullDeletedSources(db *InMemoryDB) int {
	for _, section := range []string{SectionImages, SectionManga, SectionHManga} {
		if db.IsScanning(section) {
			debugLog("[CACHE CULL] Skipping - %s scan in progress", section)
			return 0
		}
	}
	keepSet := buildAllSectionsKeepSet(db)
	if len(keepSet) == 0 {
		log.Printf("[CACHE CULL] Skipping - DB holds no files; refusing to treat the whole thumbnail cache as orphaned")
		return 0
	}
	orphans := tp.FindOrphans("", db, keepSet)
	if len(orphans) == 0 {
		return 0
	}
	log.Printf("[CACHE CULL] Found %d orphaned thumbnail(s) to remove", len(orphans))
	deleted, _ := tp.CullOrphans(orphans)
	return deleted
}

// EnforceSizeCap deletes the oldest cache files (by mtime) until the cache
// fits within capBytes. Only top-level thumbnail files are counted; the
// responsive subdirectory is included in the walk. Returns the count of
// deleted files.
func (tp *ThumbnailPool) EnforceSizeCap(capBytes int64) int {
	if capBytes <= 0 {
		return 0
	}
	var total int64
	type entry struct {
		path string
		mod  time.Time
		size int64
	}
	var files []entry
	filepath.Walk(tp.cacheDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil //nolint:nilerr // walk errors just skip the file
		}
		ext := strings.ToLower(filepath.Ext(path))
		// ".ph" placeholders count against the cap too (L3): they are real
		// bytes on disk and used to be invisible to this accounting.
		if ext != ".webp" && ext != ".jpg" && ext != ".jpeg" && ext != ".ph" {
			return nil
		}
		total += info.Size()
		files = append(files, entry{path: path, mod: info.ModTime(), size: info.Size()})
		return nil
	})
	if total <= capBytes {
		return 0
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	deleted := 0
	for _, f := range files {
		if total <= capBytes {
			break
		}
		if err := os.Remove(f.path); err != nil {
			continue
		}
		total -= f.size
		deleted++
	}
	return deleted
}

// Dead-mount watchdog. os.Stat / image decode on a hard-hung network share
// (dead SMB session, spun-down NAS) are un-cancelable syscalls: a watchdog
// goroutine can time out but cannot kill the blocked call. Rather than let
// that job hold a thumbnail worker (or, before this, THE single bucket-0
// worker) forever — which degraded every gallery in every section to 202s
// until restart — a timed-out probe marks its SECTION in backoff, so later
// jobs for the same section fail fast. The leaked probe goroutine resumes
// (or stays blocked) until the OS gives up on the mount, at worst lifting
// the cooldown early — self-healing once the share answers again.
const (
	sourceProbeTimeout  = 15 * time.Second
	sourceDecodeTimeout = 30 * time.Second
	sourceCooldown      = 60 * time.Second
)

var (
	sectionDownMu    sync.Mutex
	sectionDownUntil map[string]time.Time
)

func sectionUnresponsive(section string) bool {
	sectionDownMu.Lock()
	defer sectionDownMu.Unlock()
	if sectionDownUntil == nil {
		return false
	}
	t, ok := sectionDownUntil[section]
	if !ok {
		return false
	}
	if time.Now().Before(t) {
		return true
	}
	delete(sectionDownUntil, section)
	return false
}

func markSectionUnresponsive(section, reason string) {
	sectionDownMu.Lock()
	if sectionDownUntil == nil {
		sectionDownUntil = make(map[string]time.Time)
	}
	sectionDownUntil[section] = time.Now().Add(sourceCooldown)
	sectionDownMu.Unlock()
	log.Printf("[THUMB] %s: %s — treating section sources as unresponsive for %v (dead mount?)", section, reason, sourceCooldown)
}

// errSourceTimeout distinguishes "the source syscall itself hung" (dead mount)
// from "the file answered and told us something is wrong with it" (oversized /
// bogus header). Callers must not cache a placeholder for a hang — the file may
// be perfectly fine once the share comes back.
var errSourceTimeout = errors.New("source probe timed out")

// probeSectionSource runs a potentially-hanging source syscall on its own
// goroutine with a watchdog. On timeout the section enters backoff and the
// caller gets an error immediately instead of blocking the worker.
func probeSectionSource[T any](section, label string, timeout time.Duration, fn func() (T, error)) (T, error) {
	type probeRes struct {
		v   T
		err error
	}
	done := make(chan probeRes, 1)
	go func() {
		v, err := fn()
		done <- probeRes{v, err}
	}()
	select {
	case r := <-done:
		return r.v, r.err
	case <-time.After(timeout):
		markSectionUnresponsive(section, fmt.Sprintf("%s blocked >%v", label, timeout))
		var zero T
		return zero, fmt.Errorf("%w: source %s blocked >%v", errSourceTimeout, label, timeout)
	}
}

func (tp *ThumbnailPool) generateThumbnail(job ThumbnailJob) (string, int64, error) {
	// Snapshot config once under the lock; thumbnail workers run in background
	// goroutines and must not race a concurrent config writer.
	cfg := getCurrentConfig()
	if cfg == nil {
		return "", 0, fmt.Errorf("config not initialized")
	}
	// Find original file
	dir := cfg.Directories[job.Section]
	if dir == "" {
		return "", 0, fmt.Errorf("section not configured: %s", job.Section)
	}

	originalPath := filepath.Join(dir, job.OriginalPath)
	// Dead-mount guard: everything below touches the source with plain,
	// un-cancelable syscalls. If the share is hard-hung, fail fast (and
	// back the whole section off) instead of losing a worker forever.
	if sectionUnresponsive(job.Section) {
		return "", 0, fmt.Errorf("sources for section %s are in dead-mount backoff", job.Section)
	}
	if _, err := probeSectionSource(job.Section, "stat", sourceProbeTimeout, func() (struct{}, error) {
		_, err := os.Stat(originalPath)
		return struct{}{}, err
	}); err != nil {
		return "", 0, err
	}

	// Determine file type
	ext := strings.ToLower(filepath.Ext(originalPath))
	isVideo := isVideoFile(originalPath)
	isAnimated := ext == ".gif"
	isImage := ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".webp" || ext == ".bmp"

	cachePath := tp.GetCachePath(job.Section, job.OriginalPath, job.Bucket)

	// Check if already cached. M3: a zero-length file is a MISS, not a hit —
	// a truncated or empty entry that survives here gets served forever.
	if info, err := os.Stat(cachePath); err == nil && info.Size() > 0 {
		return cachePath, info.Size(), nil
	}
	// Also check legacy JPEG thumbnails for images (before WebP migration)
	if !isVideo && job.Bucket == 0 && strings.HasSuffix(cachePath, ".webp") {
		legacyJPGPath := strings.TrimSuffix(cachePath, ".webp") + ".jpg"
		if info, err := os.Stat(legacyJPGPath); err == nil && info.Size() > 0 {
			return legacyJPGPath, info.Size(), nil
		}
	}

	// Create cache directory
	os.MkdirAll(filepath.Dir(cachePath), 0750)

	// ---------------------------------------------------------------
	// Video thumbnail: extract keyframe at 10% of duration, resize
	// per thumbnail rules, and save as WebP. Requires ffmpeg.
	// ---------------------------------------------------------------
	if isVideo {
		if ffmpegAvailable {
			// Get video duration to calculate 10% timestamp
			duration, durationErr := getVideoDuration(originalPath)
			seekTime := duration * 0.1 // 10% into the video

			// If duration is unknown, try seeking to 1 second as a reasonable default
			if durationErr != nil || seekTime < 1.0 {
				log.Printf("[THUMB] Could not determine duration for %s (%v), using 1s seek", job.OriginalPath, durationErr)
				seekTime = 1.0
			}

			// Extract frame to a temporary JPEG file
			tmpFrame, tmpErr := os.CreateTemp("", "video-frame-*.jpg")
			if tmpErr != nil {
				log.Printf("[THUMB] Failed to create temp file for video frame extraction: %v", tmpErr)
				// Fall through to error
			} else {
				tmpFramePath := tmpFrame.Name()
				tmpFrame.Close()
				defer os.Remove(tmpFramePath)

				if extractErr := extractVideoFrame(originalPath, seekTime, tmpFramePath); extractErr != nil {
					log.Printf("[THUMB] Video frame extraction failed for %s: %v", job.OriginalPath, extractErr)
					// Fall through to error
				} else if sizeErr := checkDecodeSize(tmpFramePath); sizeErr != nil {
					// M1: the frame's dimensions come from the video's own
					// stream headers, which the file's author controls.
					log.Printf("[THUMB] Refusing to decode oversized video frame for %s: %v", job.OriginalPath, sizeErr)
				} else {
					// Frame extracted â€” now resize and save as WebP thumbnail
					src, imgErr := imaging.Open(tmpFramePath)
					if imgErr != nil {
						log.Printf("[THUMB] Failed to open extracted video frame %s: %v", tmpFramePath, imgErr)
						// Fall through to error
					} else {
						bounds := src.Bounds()
						origWidth := bounds.Dx()
						origHeight := bounds.Dy()

						// Calculate target dimensions using config thumb settings
						maxWidth := cfg.ThumbMaxWidth
						maxHeight := cfg.ThumbMaxHeight
						scaleFactor := cfg.ThumbScaleFactor
						var newWidth, newHeight int

						if scaleFactor > 0 && scaleFactor < 1.0 {
							newWidth = int(float64(origWidth) * scaleFactor)
							newHeight = int(float64(origHeight) * scaleFactor)
						} else {
							newWidth = origWidth
							newHeight = origHeight
						}
						if maxWidth > 0 && newWidth > maxWidth {
							ratio := float64(maxWidth) / float64(newWidth)
							newWidth = maxWidth
							newHeight = int(float64(newHeight) * ratio)
						}
						if maxHeight > 0 && newHeight > maxHeight {
							ratio := float64(maxHeight) / float64(newHeight)
							newHeight = maxHeight
							newWidth = int(float64(newWidth) * ratio)
						}
						if newWidth > origWidth || newHeight > origHeight {
							newWidth = origWidth
							newHeight = origHeight
						}
						if newWidth < 1 {
							newWidth = 1
						}
						if newHeight < 1 {
							newHeight = 1
						}

						dst := imaging.Thumbnail(src, newWidth, newHeight, imaging.Box)

						var thumbPath string
						if job.Bucket == 0 {
							// Thumbnail â€” save as WebP via ffmpeg, fallback to JPEG
							actualPath, webpErr := resizeAndSaveAsWebP(dst, cachePath, 80)
							if webpErr != nil {
								return "", 0, fmt.Errorf("failed to save video thumbnail: %w", webpErr)
							}
							thumbPath = actualPath
						} else {
							// Responsive video frame â€” save as JPEG (bucket path uses original ext)
							if saveErr := saveToCache(dst, cachePath, imaging.JPEGQuality(85)); saveErr != nil {
								return "", 0, fmt.Errorf("failed to save video frame thumbnail: %w", saveErr)
							}
							thumbPath = cachePath
						}

						debugLog("Generated video thumbnail: %s (frame at %.1fs, %dx%d -> %dx%d, bucket: %d)",
							job.OriginalPath, seekTime, origWidth, origHeight, newWidth, newHeight, job.Bucket)

						// L4: never nil-deref a file that vanished between save
						// and stat — that panic is swallowed by the worker's
						// recover and the caller then waits the full timeout.
						return thumbPath, sizeOrZero(thumbPath), nil
					}
				}
			}
		}

		// No ffmpeg available â€” cannot generate a video thumbnail.
		// Videos must never be streamed as thumbnails; return an error.
		return "", 0, fmt.Errorf("ffmpeg required for video thumbnail: %s", job.OriginalPath)
	}

	// ---------------------------------------------------------------
	// Animated image thumbnail (GIF): extract first frame via ffmpeg,
	// resize, and save as static WebP. If ffmpeg unavailable, return
	// error â€” never stream a raw animated file as a thumbnail.
	// ---------------------------------------------------------------
	if isAnimated {
		if !ffmpegAvailable {
			return "", 0, fmt.Errorf("ffmpeg required for animated thumbnail (GIF): %s", job.OriginalPath)
		}

		// Extract first frame to a temporary JPEG file
		tmpFrame, tmpErr := os.CreateTemp("", "gif-frame-*.jpg")
		if tmpErr != nil {
			return "", 0, fmt.Errorf("failed to create temp file for GIF frame: %w", tmpErr)
		}
		tmpFramePath := tmpFrame.Name()
		tmpFrame.Close()
		defer os.Remove(tmpFramePath)

		// Seek to 0 seconds â€” first frame
		if extractErr := extractVideoFrame(originalPath, 0, tmpFramePath); extractErr != nil {
			return "", 0, fmt.Errorf("failed to extract GIF first frame: %w", extractErr)
		}

		// M1: the GIF's first frame is sized by the file's own headers — cap
		// before decoding it.
		if sizeErr := checkDecodeSize(tmpFramePath); sizeErr != nil {
			return "", 0, sizeErr
		}

		// Open the extracted frame and resize it as a thumbnail
		src, imgErr := imaging.Open(tmpFramePath)
		if imgErr != nil {
			return "", 0, fmt.Errorf("failed to open extracted GIF frame: %w", imgErr)
		}

		bounds := src.Bounds()
		origWidth := bounds.Dx()
		origHeight := bounds.Dy()

		// Calculate target dimensions using same logic as video thumbnails
		maxWidth := cfg.ThumbMaxWidth
		maxHeight := cfg.ThumbMaxHeight
		scaleFactor := cfg.ThumbScaleFactor
		var newWidth, newHeight int

		if scaleFactor > 0 && scaleFactor < 1.0 {
			newWidth = int(float64(origWidth) * scaleFactor)
			newHeight = int(float64(origHeight) * scaleFactor)
		} else {
			newWidth = origWidth
			newHeight = origHeight
		}
		if maxWidth > 0 && newWidth > maxWidth {
			ratio := float64(maxWidth) / float64(newWidth)
			newWidth = maxWidth
			newHeight = int(float64(newHeight) * ratio)
		}
		if maxHeight > 0 && newHeight > maxHeight {
			ratio := float64(maxHeight) / float64(newHeight)
			newHeight = maxHeight
			newWidth = int(float64(newWidth) * ratio)
		}
		if newWidth > origWidth || newHeight > origHeight {
			newWidth = origWidth
			newHeight = origHeight
		}
		if newWidth < 1 {
			newWidth = 1
		}
		if newHeight < 1 {
			newHeight = 1
		}

		dst := imaging.Thumbnail(src, newWidth, newHeight, imaging.Box)

		if job.Bucket == 0 {
			actualPath, webpErr := resizeAndSaveAsWebP(dst, cachePath, 80)
			if webpErr != nil {
				return "", 0, webpErr
			}
			cachePath = actualPath
		} else {
			if saveErr := saveToCache(dst, cachePath, imaging.JPEGQuality(85)); saveErr != nil {
				return "", 0, fmt.Errorf("failed to save GIF frame thumbnail: %w", saveErr)
			}
		}

		debugLog("Generated animated thumbnail: %s (%dx%d -> %dx%d, bucket: %d)",
			job.OriginalPath, origWidth, origHeight, newWidth, newHeight, job.Bucket)

		info, statErr := os.Stat(cachePath)
		if statErr != nil {
			return cachePath, 0, fmt.Errorf("animated thumbnail cache file missing after generation: %w", statErr)
		}
		return cachePath, info.Size(), nil
	}

	// ---------------------------------------------------------------
	// Image thumbnail generation (static images only)
	// ---------------------------------------------------------------
	if isImage {
		// M1: reject a decompression bomb before any pixel data is allocated.
		// This is a hard failure rather than falling through to the ffmpeg
		// rescue below: ffmpeg allocates full-frame buffers too, so "rescuing"
		// a bomb just moves the OOM into a child process.
		// Both the header read and the decode are watchdogged: either can
		// hang un-cancelably on a dead mount.
		if _, sizeErr := probeSectionSource(job.Section, "decode-header", sourceProbeTimeout, func() (struct{}, error) {
			return struct{}{}, checkDecodeSize(originalPath)
		}); sizeErr != nil {
			if !errors.Is(sizeErr, errSourceTimeout) {
				// The file answered and its own header is the problem
				// (decompression bomb / bogus dimensions). Streaming the
				// full-size original is never an acceptable thumbnail answer, so
				// cache the broken-image placeholder exactly like any other
				// undecodable source: the endpoint then serves PLACEHOLDER (with
				// the normal 5-min self-healing retry) instead of re-queueing a
				// doomed job on every single page view.
				log.Printf("[THUMB] Source header rejected (oversized/invalid) for %s: %v — caching placeholder", job.OriginalPath, sizeErr)
				actualPath, phErr := tp.writePlaceholderThumb(tp.placeholderCachePath(job.Section, job.OriginalPath))
				if phErr != nil {
					return "", 0, sizeErr
				}
				return actualPath, sizeOrZero(actualPath), nil
			}
			log.Printf("[THUMB] Source header check timed out (dead mount?) for %s: %v", job.OriginalPath, sizeErr)
			return "", 0, sizeErr
		}

		src, err := probeSectionSource(job.Section, "decode", sourceDecodeTimeout, func() (image.Image, error) {
			return imaging.Open(originalPath)
		})
		if err != nil {
			// Go's imaging stack can't decode this file (odd JPEG chroma
			// subsampling it rejects, a format it doesn't know) but ffmpeg
			// usually can — try transcoding the real thumbnail straight to
			// the cache path BEFORE surrendering to a broken-image
			// placeholder. Success also clears any stale ".ph" sidecar so
			// the request path stops re-queueing this source.
			fw, fh := cfg.ThumbMaxWidth, cfg.ThumbMaxHeight
			if job.Bucket > 0 {
				fw, fh = job.Bucket, job.Bucket
			}
			if job.Width > 0 || job.Height > 0 {
				fw, fh = job.Width, job.Height
			}
			if ffmpegAvailable {
				if tErr := ffmpegThumbFromUndecodable(originalPath, cachePath, fw, fh); tErr == nil {
					if info, statErr := os.Stat(cachePath); statErr == nil {
						log.Printf("[THUMB] Go decode failed (%v); ffmpeg rescued thumbnail: %s", err, job.OriginalPath)
						os.Remove(tp.placeholderCachePath(job.Section, job.OriginalPath))
						return cachePath, info.Size(), nil
					}
					// ffmpeg exited 0 but left nothing usable — clean the
					// partial file and fall through to the placeholder.
					os.Remove(cachePath)
				} else {
					log.Printf("[THUMB] ffmpeg rescue failed for %s: %v", job.OriginalPath, tErr)
				}
			}
			// Undecodable image (corrupt, truncated, zero-byte, or an
			// unsupported-but-indexed format). Write the broken-image
			// placeholder to a DISTINCT placeholder cache path (".ph" infix):
			//  - the real-thumb early-exit/CheckCache ignore it, so the next
			//    on-demand request RETRIES generation (self-healing for
			//    transient failures, e.g. a file locked by an in-progress
			//    download when the first attempt ran),
			//  - the bulk audit counts it present, so scans never re-queue it,
			//  - the endpoint serves the placeholder directly (no 202 churn).
			log.Printf("[THUMB] Image undecodable — caching placeholder: %s (%v)", job.OriginalPath, err)
			actualPath, phErr := tp.writePlaceholderThumb(tp.placeholderCachePath(job.Section, job.OriginalPath))
			if phErr != nil {
				return "", 0, fmt.Errorf("failed to open image: %w", err)
			}
			// L4: see the video branch.
			return actualPath, sizeOrZero(actualPath), nil
		}

		// Get original dimensions
		bounds := src.Bounds()
		origWidth := bounds.Dx()
		origHeight := bounds.Dy()

		// Calculate target dimensions
		var newWidth, newHeight int

		if job.Width > 0 || job.Height > 0 {
			// Responsive sizing: use actual requested dimensions (with DPR already applied)
			requestedWidth := job.Width
			requestedHeight := job.Height

			if origWidth > origHeight {
				if origWidth > requestedWidth {
					newWidth = requestedWidth
					newHeight = int(float64(origHeight) * float64(requestedWidth) / float64(origWidth))
				} else {
					newWidth = origWidth
					newHeight = origHeight
				}
			} else {
				if origHeight > requestedHeight {
					newHeight = requestedHeight
					newWidth = int(float64(origWidth) * float64(requestedHeight) / float64(origHeight))
				} else {
					newWidth = origWidth
					newHeight = origHeight
				}
			}
		} else if job.Bucket > 0 {
			maxDim := job.Bucket
			if origWidth > origHeight {
				if origWidth > maxDim {
					newWidth = maxDim
					newHeight = int(float64(origHeight) * float64(maxDim) / float64(origWidth))
				} else {
					newWidth = origWidth
					newHeight = origHeight
				}
			} else {
				if origHeight > maxDim {
					newHeight = maxDim
					newWidth = int(float64(origWidth) * float64(maxDim) / float64(origHeight))
				} else {
					newWidth = origWidth
					newHeight = origHeight
				}
			}
		} else {
			// Legacy sizing using config (thumbnail / bucket 0)
			maxWidth := cfg.ThumbMaxWidth
			maxHeight := cfg.ThumbMaxHeight
			scaleFactor := cfg.ThumbScaleFactor

			if scaleFactor > 0 && scaleFactor < 1.0 {
				newWidth = int(float64(origWidth) * scaleFactor)
				newHeight = int(float64(origHeight) * scaleFactor)
			} else {
				newWidth = origWidth
				newHeight = origHeight
			}

			if maxWidth > 0 && newWidth > maxWidth {
				ratio := float64(maxWidth) / float64(newWidth)
				newWidth = maxWidth
				newHeight = int(float64(newHeight) * ratio)
			}
			if maxHeight > 0 && newHeight > maxHeight {
				ratio := float64(maxHeight) / float64(newHeight)
				newHeight = maxHeight
				newWidth = int(float64(newWidth) * ratio)
			}
		}

		// Ensure we don't upscale
		if newWidth > origWidth || newHeight > origHeight {
			newWidth = origWidth
			newHeight = origHeight
		}

		// Ensure minimum dimensions (1x1)
		if newWidth < 1 {
			newWidth = 1
		}
		if newHeight < 1 {
			newHeight = 1
		}

		// Resize using Box resampling (fast, sufficient for cache-tier thumbs)
		dst := imaging.Thumbnail(src, newWidth, newHeight, imaging.Box)

		if job.Bucket == 0 {
			// Thumbnail tier â€” output as WebP for smaller file sizes
			// resizeAndSaveAsWebP uses ffmpeg if available, falls back to JPEG
			actualPath, webpErr := resizeAndSaveAsWebP(dst, cachePath, 80)
			if webpErr != nil {
				return "", 0, fmt.Errorf("failed to save thumbnail: %w", webpErr)
			}
			// Use the actual path (may differ from cachePath if JPEG fallback was used)
			cachePath = actualPath
		} else {
			// Responsive tier â€” save with original extension (cache path already has correct ext)
			srcExt := strings.ToLower(filepath.Ext(originalPath))
			if srcExt == ".webp" {
				err = saveToCache(dst, cachePath, imaging.JPEGQuality(85))
			} else {
				err = saveToCache(dst, cachePath)
			}
			if err != nil {
				return "", 0, fmt.Errorf("failed to save thumbnail: %w", err)
			}
		}

		debugLog("Generated thumbnail: %s (%dx%d -> %dx%d, bucket: %d)", job.OriginalPath, origWidth, origHeight, newWidth, newHeight, job.Bucket)
	} else {
		// Indexed-but-undecodable extension reached the tail without any
		// generation branch running (e.g. .svg — mediaExts includes it but
		// the Go imaging stack has no decoder). Without this, the shared
		// tail below os.Stat()s a file that was never written and nil-
		// pointer panics the worker, killing every queued thumbnail job
		// behind it (reported: "some thumbnails for series and books are
		// failing to generate" + endless 202s until restart).
		// Try ffmpeg first — it can rasterize formats Go has no decoder
		// for (tif, heic, ...) — and only placeholder if that fails too.
		tfw, tfh := cfg.ThumbMaxWidth, cfg.ThumbMaxHeight
		if job.Bucket > 0 {
			tfw, tfh = job.Bucket, job.Bucket
		}
		if job.Width > 0 || job.Height > 0 {
			tfw, tfh = job.Width, job.Height
		}
		if ffmpegAvailable && ffmpegThumbFromUndecodable(originalPath, cachePath, tfw, tfh) == nil {
			log.Printf("[THUMB] No Go decode path for %s; ffmpeg rescued thumbnail", job.OriginalPath)
			os.Remove(tp.placeholderCachePath(job.Section, job.OriginalPath))
		} else {
			log.Printf("[THUMB] No generation path for %s — caching placeholder", job.OriginalPath)
			actualPath, phErr := tp.writePlaceholderThumb(tp.placeholderCachePath(job.Section, job.OriginalPath))
			if phErr != nil {
				return "", 0, fmt.Errorf("no generation path for %s: %w", job.OriginalPath, phErr)
			}
			// Return DIRECTLY (like the image-undecodable branch): falling
			// through would os.Remove() the .ph we just wrote (it deletes the
			// sidecar that "successful generation" supersedes) and the shared
			// tail would then stat a file that no longer exists.
			return actualPath, sizeOrZero(actualPath), nil
		}
	}

	// A successful generation supersedes any cached broken-image placeholder
	// for this source — remove the ".ph" sidecar so the endpoint stops
	// serving the placeholder and the self-healing retry loop ends.
	os.Remove(tp.placeholderCachePath(job.Section, job.OriginalPath))

	info, statErr := os.Stat(cachePath)
	if statErr != nil {
		return "", 0, fmt.Errorf("thumbnail cache file missing after generation: %w", statErr)
	}
	return cachePath, info.Size(), nil
}

// resizeAndSaveAsWebP saves a resized image as WebP. It first saves the image
// to a temporary JPEG file, then converts it to WebP using ffmpeg (if available).
// If ffmpeg is not available, it falls back to saving directly as JPEG.
// Returns the actual file path where the thumbnail was saved (may differ from
// cachePath if a JPEG fallback was used).
func resizeAndSaveAsWebP(dst *image.NRGBA, cachePath string, quality int) (string, error) {
	if ffmpegAvailable {
		// Save resized image to temp JPEG first
		tmpJPEG, err := os.CreateTemp("", "thumb-*.jpg")
		if err != nil {
			// Can't create temp file â€” fall back to JPEG
			log.Printf("[THUMB] Failed to create temp file for WebP conversion: %v, falling back to JPEG", err)
			return saveAsJPEGFallback(dst, cachePath)
		}
		tmpJPEGPath := tmpJPEG.Name()
		tmpJPEG.Close()
		defer os.Remove(tmpJPEGPath)

		// Save resized image as high-quality JPEG to temp file
		if err := imaging.Save(dst, tmpJPEGPath, imaging.JPEGQuality(95)); err != nil {
			return "", fmt.Errorf("failed to save temp JPEG for WebP conversion: %w", err)
		}

		// Convert JPEG â†’ WebP using ffmpeg
		if err := convertToWebP(tmpJPEGPath, cachePath); err != nil {
			log.Printf("[THUMB] ffmpeg WebP conversion failed: %v, falling back to JPEG for %s", err, cachePath)
			// ffmpeg conversion failed â€” save as JPEG under .jpg path
			_ = os.Remove(cachePath) // remove any partial WebP
			return saveAsJPEGFallback(dst, cachePath)
		}

		return cachePath, nil
	}

	// No ffmpeg â€” fall back to saving as JPEG using the Go imaging library
	return saveAsJPEGFallback(dst, cachePath)
}

// saveAsJPEGFallback saves the thumbnail as JPEG when ffmpeg/WebP is unavailable.
// It replaces the .webp extension in cachePath with .jpg and saves there.
// Returns the actual path where the file was saved.
func saveAsJPEGFallback(dst *image.NRGBA, cachePath string) (string, error) {
	// Since bucket-0 thumbs use .webp in cache path, but we can't produce WebP,
	// save as JPEG under a .jpg path instead.
	jpegPath := strings.TrimSuffix(cachePath, ".webp") + ".jpg"
	// M3: atomic publish (see saveToCache).
	if err := saveToCache(dst, jpegPath, imaging.JPEGQuality(80)); err != nil {
		return "", fmt.Errorf("failed to save JPEG fallback thumbnail: %w", err)
	}
	return jpegPath, nil
}

func (tp *ThumbnailPool) GetStats() (hits, misses uint64) {
	return tp.cacheHits.Load(), tp.cacheMiss.Load()
}

// GenerateThumbnail generates a thumbnail for a specific file synchronously
// prewarmQueueLowWater is the bucket-0 queue depth at which bulk pre-warm
// stops feeding and waits: warm-up jobs must interleave with interactive
// requests, not occupy every slot so a real user thumbnail queues behind
// hours of background work.
const prewarmQueueLowWater = 32

// prewarmThumbnails feeds an audit's missing files to the pool in the
// background without ever blocking on individual decodes. The old pattern —
// a serial loop calling GenerateThumbnail (Submit + 60s wait) — meant one
// stalled SMB file blocked the entire batch for a minute at a time, queued
// user thumbnails behind the whole remaining backlog, and ignored shutdown.
// Here jobs go through TrySubmit (so pool-level dedup applies), the loop
// throttles itself while the queue is deeper than the low-water mark (so
// user requests interleave), and shutdown exits promptly.
func prewarmThumbnails(pool *ThumbnailPool, section string, files []MediaFile) {
	if pool == nil || len(files) == 0 {
		return
	}
	throttled := false
	for _, file := range files {
		for {
			if pool.shuttingDown.Load() {
				return
			}
			if l := len(pool.thumbQueue); l > prewarmQueueLowWater {
				if !throttled {
					log.Printf("[THUMB] Pre-warm throttled for %s (%d queued)", section, l)
					throttled = true
				}
				time.Sleep(500 * time.Millisecond)
				continue
			}
			break
		}
		if err := pool.TrySubmit(ThumbnailJob{
			OriginalPath: file.Path,
			Section:      section,
			Bucket:       0,
			Result:       make(chan ThumbnailResult, 1),
		}); err != nil {
			if strings.Contains(err.Error(), "shutting down") {
				return
			}
			// Full queue right at the check: brief pause, then re-enter throttle.
			time.Sleep(200 * time.Millisecond)
		}
		throttled = false
	}
}

func GenerateThumbnail(relPath, section string) error {
	if thumbnailPool == nil {
		return fmt.Errorf("thumbnail pool not initialized")
	}

	// Use bucket 0 (config-based sizing)
	job := ThumbnailJob{
		OriginalPath: relPath,
		Section:      section,
		Bucket:       0,
		Result:       make(chan ThumbnailResult, 1),
	}

	thumbnailPool.Submit(job)

	// Wait for result with timeout
	select {
	case result := <-job.Result:
		return result.Error
	case <-time.After(60 * time.Second):
		return fmt.Errorf("thumbnail generation timeout")
	}
}

func (tp *ThumbnailPool) QueueLen() int {
	return len(tp.queue)
}

// webpMaxDimension is the maximum width or height that the libwebp encoder can
// handle. Images exceeding this in either dimension will fail to encode as WebP
// via ffmpeg. When an image exceeds this limit after responsive resizing, we
// either clamp it down proportionally (losing a small amount of resolution) or
// fall back to JPEG encoding which supports dimensions up to 65535.
const webpMaxDimension = 16383

// calcResizeDimensions calculates target dimensions for responsive image resizing,
// maintaining aspect ratio. This logic is shared between the streaming path
// (streamResponsiveImage) and the thumbnail path (generateThumbnail) to avoid
// drift. width and height are the viewport dimensions (before DPR scaling).
// dpr is the device pixel ratio. Returns the target pixel dimensions after DPR
// application and aspect-ratio-preserving resize.
func calcResizeDimensions(origWidth, origHeight, width, height int, dpr float64) (newWidth, newHeight int) {
	scaledWidth := int(float64(width) * dpr)
	scaledHeight := int(float64(height) * dpr)

	// Width-only mode (height == 0): constrain by width only.
	// Used for manga/h-manga vertical strip readers where height is unconstrained.
	if scaledHeight <= 0 {
		if origWidth > scaledWidth {
			newWidth = scaledWidth
			newHeight = int(float64(origHeight) * float64(scaledWidth) / float64(origWidth))
		} else {
			newWidth = origWidth
			newHeight = origHeight
		}
	} else if origWidth > origHeight {
		// Landscape
		if origWidth > scaledWidth {
			newWidth = scaledWidth
			newHeight = int(float64(origHeight) * float64(scaledWidth) / float64(origWidth))
		} else {
			newWidth = origWidth
			newHeight = origHeight
		}
	} else {
		// Portrait
		if origHeight > scaledHeight {
			newHeight = scaledHeight
			newWidth = int(float64(origWidth) * float64(scaledHeight) / float64(origHeight))
		} else {
			newWidth = origWidth
			newHeight = origHeight
		}
	}

	// Don't upscale
	if newWidth > origWidth || newHeight > origHeight {
		newWidth = origWidth
		newHeight = origHeight
	}
	if newWidth < 1 {
		newWidth = 1
	}
	if newHeight < 1 {
		newHeight = 1
	}

	return newWidth, newHeight
}

// streamResponsiveImage generates a viewport-sized image and streams it directly
// to the HTTP response using chunked transfer encoding, without buffering the
// entire output in memory. This allows the browser to begin decoding and rendering
// the image as data arrives, providing a significantly better perceived load time
// compared to buffering the entire response before sending.
//
// The function tries these formats in order:
//  1. WebP via ffmpeg piped directly to the response (best compression + streaming)
//  2. JPEG via Go imaging library streamed to the response
//  3. Original file served directly via http.ServeContent (already streams)
//
// WebP does not support progressive/interlaced display in the JPEG sense, but it
// does support incremental decoding â€” browsers use all available bytes to render
// rows as they arrive. By streaming the output via chunked transfer encoding,
// bytes reach the browser during encoding rather than after, enabling this
// incremental rendering. This is the primary benefit: eliminating the latency of
// waiting for the full encode + full send before the browser sees a single pixel.
//
// For the preload/blob path (used by preloadCache on the frontend), images are
// fetched via normal GET requests that consume the full streamed response into a
// blob, which works seamlessly with chunked transfer encoding.
func streamResponsiveImage(ctx context.Context, c *gin.Context, originalPath string, width, height int, dpr float64, cfg *Config, sanitizedPath, section string, bucket, index, total int, preloadCount int, nextPaths, prevPaths []string, cacheControl string) {
	// Check for early cancellation
	select {
	case <-ctx.Done():
		return
	default:
	}

	// Check if file exists
	if _, err := os.Stat(originalPath); err != nil {
		c.JSON(404, gin.H{"error": "Not found"})
		return
	}

	// Check if it's an image
	ext := strings.ToLower(filepath.Ext(originalPath))
	isImage := ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".webp" || ext == ".bmp"
	if !isImage {
		// Not an image format we can resize â€” fall back to streaming the original
		c.File(originalPath)
		return
	}

	// GIFs should be served as-is via streaming (animated format, skip resizing)
	if ext == ".gif" {
		c.File(originalPath)
		return
	}

	// Check for cancellation before opening image
	select {
	case <-ctx.Done():
		return
	default:
	}

	// Open the source image. The decode (and any WebP clamp re-decode) fully
	// materializes the image in RAM â€” tens of MB per tall manga strip â€” so
	// this section is capped by streamDecodeSem regardless of how many
	// connection slots are active. The slot is held through the WebP clamp
	// preparation AND the encode/stream phase, and released exactly once by
	// the deferred receive below (when the handler returns).
	select {
	case <-ctx.Done():
		return
	case streamDecodeSem <- struct{}{}:
	}
	defer func() { <-streamDecodeSem }()

	// M1: refuse to decode an oversized source, but degrade gracefully by
	// streaming the original bytes instead — no allocation happens on that
	// path, so there is no bomb risk (c.File streams with range support).
	if sizeErr := checkDecodeSize(originalPath); sizeErr != nil {
		log.Printf("[MEDIA STREAM] Refusing to decode oversized image %s, serving original: %v", sanitizedPath, sizeErr)
		c.Header("X-Fallback", "oversized")
		c.File(originalPath)
		return
	}

	src, err := imaging.Open(originalPath)
	if err != nil {
		// Failed to open â€” fall back to streaming the original file.
		// c.File() uses http.ServeContent which supports range requests and streaming.
		log.Printf("[MEDIA STREAM] Failed to open image %s, serving original: %v", sanitizedPath, err)
		c.Header("X-Fallback", "open-error")
		c.File(originalPath)
		return
	}

	// Get original dimensions
	bounds := src.Bounds()
	origWidth := bounds.Dx()
	origHeight := bounds.Dy()

	// Calculate target dimensions using shared logic
	newWidth, newHeight := calcResizeDimensions(origWidth, origHeight, width, height, dpr)

	// Resize using Lanczos resampling
	dst := imaging.Thumbnail(src, newWidth, newHeight, imaging.Lanczos)

	// If the resized image still exceeds WebP's maximum dimension (16383px),
	// clamp it proportionally. This primarily affects very tall manga strip
	// images where the original height can exceed 16000px. The clamped dimensions
	// are used for WebP streaming; JPEG fallback handles the full resolution.
	//
	// For example, an 800Ã—16956 image becomes 800Ã—16383 â€” a mere 3.4% reduction
	// in height that preserves the reading experience while ensuring WebP encoding
	// succeeds. Without this clamp, ffmpeg would fail with "Picture size is too
	// large" and return zero bytes while already committing Content-Type: image/webp.
	clampedForWebP := false
	webpWidth, webpHeight := newWidth, newHeight
	if webpWidth > webpMaxDimension {
		ratio := float64(webpMaxDimension) / float64(webpWidth)
		webpWidth = webpMaxDimension
		webpHeight = int(float64(webpHeight) * ratio)
		if webpHeight < 1 {
			webpHeight = 1
		}
		clampedForWebP = true
	}
	if webpHeight > webpMaxDimension {
		ratio := float64(webpMaxDimension) / float64(webpHeight)
		webpHeight = webpMaxDimension
		webpWidth = int(float64(webpWidth) * ratio)
		if webpWidth < 1 {
			webpWidth = 1
		}
		clampedForWebP = true
	}

	// If we clamped for WebP, resize the image to the clamped dimensions.
	// The full-resolution dst is kept around for the JPEG fallback path.
	var webpDst *image.NRGBA
	if clampedForWebP {
		webpDst = imaging.Thumbnail(src, webpWidth, webpHeight, imaging.Lanczos)
	} else {
		webpDst = dst
	}
	// Decode + resize are done. The streamDecodeSem slot is NOT released
	// here: it is released exactly once by the deferred receive at the top
	// of this function (after acquire). An earlier version also released
	// manually at this point â€” a double-release that drained the 3-slot
	// semaphore until the deferred receive of a returning handler blocked
	// forever, wedging the request *after* its body bytes were written
	// (client saw the data but never the chunked terminator â†’ "transfer
	// cut off halfway"), and leaking the goroutine, its connection slot,
	// and its metrics entry. Keep the single release-on-return invariant.

	// Check for cancellation before encoding
	select {
	case <-ctx.Done():
		return
	default:
	}

	// Version the streamed response with the source file's mtime so the
	// client can append ?v=<mtime> to future URLs for the same file,
	// letting its HTTP/SW cache stay keyed per file version.
	setFileVersionHeaders(c, originalPath)

	// Try WebP encoding via ffmpeg if available â€” best compression + streaming.
	// ffmpeg pipes WebP output directly to the response, so bytes start flowing
	// immediately as ffmpeg encodes, without buffering the entire image first.
	if ffmpegAvailable {
		streamed := streamWebPViaFfmpeg(c, webpDst, cfg, sanitizedPath, section, bucket, index, total, preloadCount, nextPaths, prevPaths, width, height, dpr, origWidth, origHeight, webpWidth, webpHeight, cacheControl)
		if streamed {
			return
		}
		// ffmpeg failed â€” fall through to JPEG streaming
		log.Printf("[MEDIA STREAM] ffmpeg WebP stream failed for %s, falling back to JPEG streaming", sanitizedPath)
	}

	// Fallback: encode as JPEG and stream via chunked transfer encoding.
	// JPEG is universally supported and Go's image/jpeg supports progressive mode,
	// which produces multiple scans (coarse â†’ fine) that browsers render incrementally.
	// Even without progressive mode, streaming via c.Stream() eliminates the latency
	// of buffering the entire response before sending.

	if cfg.EnablePreloading && index >= 0 && total > 0 && (section == SectionImages || section == SectionHManga) {
		addPreloadHeadersWithCount(c, "/api/media", sanitizedPath, section, bucket, index, total, preloadCount, nextPaths, prevPaths, width, height, dpr)
	}

	// Encode as JPEG in memory, then stream to the client via chunked transfer encoding.
	// Although this still requires buffering the full encode in memory, using c.Stream()
	// with chunked transfer encoding avoids the need for a Content-Length header,
	// allowing the browser to start processing the response marginally sooner.
	//
	// This path is only used when ffmpeg is unavailable for WebP streaming â€” the
	// ffmpeg path (streamWebPViaFfmpeg) is preferred because it provides true
	// byte-by-byte streaming from the encoder output pipe directly to the client.
	var jpegBuf bytes.Buffer
	if encodeErr := imaging.Encode(&jpegBuf, dst, imaging.JPEG, imaging.JPEGQuality(85)); encodeErr != nil {
		log.Printf("[MEDIA STREAM] JPEG encode error for %s: %v", sanitizedPath, encodeErr)
		// Fall back to serving the original file â€” let c.File set the correct Content-Type
		c.Header("X-Fallback", "encode-error")
		c.File(originalPath)
		return
	}

	// Set response headers AFTER successful encode so they match the actual content.
	// If we set Content-Type before encoding and encoding fails, we'd serve the
	// original file (which may be PNG/WebP/etc.) with an incorrect Content-Type.
	c.Header("Content-Type", "image/jpeg")
	c.Header("X-Cache", "MEMORY-STREAM")
	c.Header("X-Image-Bucket", strconv.Itoa(bucket))
	c.Header("Cache-Control", cacheControl)
	setFileVersionHeaders(c, originalPath)

	c.Stream(func(w io.Writer) bool {
		_, copyErr := io.Copy(w, bytes.NewReader(jpegBuf.Bytes()))
		if copyErr != nil {
			log.Printf("[MEDIA STREAM] JPEG stream error for %s: %v", sanitizedPath, copyErr)
		}
		return false // done streaming
	})

	debugLog("Streamed responsive image (JPEG fallback): %s (%dx%d -> %dx%d)", originalPath, origWidth, origHeight, newWidth, newHeight)
}

// streamWebPViaFfmpeg attempts to encode the image as WebP using ffmpeg and
// stream the output directly to the HTTP response. Returns true if the image
// was successfully streamed, false if ffmpeg failed (caller should fall back).
//
// This pipes ffmpeg's stdout directly to the HTTP response writer, so WebP
// encoded bytes reach the browser as they're produced â€” no buffering of the
// entire WebP file in memory. Combined with WebP's incremental decoding support,
// this means the browser can start rendering rows as soon as data arrives.
//
// Safety: Uses context cancellation with a configurable timeout to kill the
// ffmpeg process if it hangs or the client disconnects. The pipe goroutine
// is also cancelled on context expiry to prevent goroutine leaks.
func streamWebPViaFfmpeg(c *gin.Context, img *image.NRGBA, cfg *Config, sanitizedPath, section string, bucket, index, total int, preloadCount int, nextPaths, prevPaths []string, width, height int, dpr float64, origWidth, origHeight, newWidth, newHeight int, cacheControl string) bool {
	// Safety check: WebP has a maximum dimension of 16383 pixels. If either
	// dimension exceeds this limit, ffmpeg/libwebp will fail with
	// "Picture size is too large" and produce zero output bytes. This results
	// in a 200 OK response with Content-Type: image/webp but an empty body.
	// Return false here so the caller falls back to JPEG streaming, which
	// supports dimensions up to 65535.
	if newWidth > webpMaxDimension || newHeight > webpMaxDimension {
		log.Printf("[MEDIA STREAM] Image dimensions %dx%d exceed WebP max of %d for %s, falling back to JPEG",
			newWidth, newHeight, webpMaxDimension, sanitizedPath)
		return false
	}

	// Create a context with timeout to prevent hung ffmpeg processes from
	// consuming resources indefinitely. The timeout mirrors the server's
	// request timeout configuration.
	timeout := time.Duration(cfg.RequestTimeoutSec) * time.Second
	if timeout < 10*time.Second {
		timeout = 10 * time.Second // minimum timeout
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
	defer cancel()

	// Step 1: Encode the resized image as JPEG via a pipe for ffmpeg input.
	// We use io.Pipe instead of a temp file to avoid disk I/O latency.
	srcPipeReader, srcPipeWriter := io.Pipe()

	// Track pipe goroutine completion so we can wait for it before returning.
	pipeDone := make(chan struct{})

	// Write JPEG to pipe in a goroutine so we can simultaneously pipe it to ffmpeg.
	// The goroutine exits when: jpeg.Encode finishes, the write end is closed,
	// or the context is cancelled (via closing the read end).
	go func() {
		defer close(pipeDone)
		defer srcPipeWriter.Close()

		jpegErr := jpeg.Encode(srcPipeWriter, img, &jpeg.Options{Quality: 95})
		if jpegErr != nil {
			log.Printf("[MEDIA STREAM] JPEG pipe encode error for %s: %v", sanitizedPath, jpegErr)
		}
	}()

	// Step 2: Run ffmpeg with input from pipe and output WebP to a temp FILE.
	// Use CommandContext so ffmpeg is killed when the context expires (timeout
	// or client disconnect). This prevents orphaned ffmpeg processes.
	//
	// IMPORTANT: When reading from a pipe, ffmpeg cannot seek backwards to probe
	// the input format. Without an explicit -f flag, ffmpeg fails with
	// "Invalid data found when processing input" because it can't detect the
	// JPEG format from a non-seekable stream. The -f image2pipe flag tells ffmpeg
	// to expect a single JPEG image from the pipe.
	//
	// OUTPUT MUST BE A SEEKABLE FILE, NOT pipe:1. ffmpeg's WebP pipe muxer
	// writes placeholder size fields it cannot back-patch (RIFF size AND VP8
	// chunk header), producing a container that ffmpeg itself accepts but
	// Chromium's WebP demuxer rejects — modal/reader images "load and cache
	// but display blank". A temp file takes the seekable-muxer path, identical
	// to the thumbnail pipeline whose output decodes fine. Single images are
	// tens to hundreds of KB, so the extra disk IO is negligible.
	tmpOut, err := os.CreateTemp("", "mv-webp-*.webp")
	if err != nil {
		log.Printf("[MEDIA STREAM] Failed to create temp file for ffmpeg output: %v", err)
		srcPipeReader.Close()
		<-pipeDone
		return false
	}
	tmpPath := tmpOut.Name()
	tmpOut.Close()
	defer os.Remove(tmpPath)

	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-nostdin",
		"-y",               // Overwrite the temp file (os.CreateTemp pre-creates it)
		"-f", "image2pipe", // Input format: JPEG image from pipe (required for pipe input)
		"-i", "pipe:0", // Read JPEG from stdin pipe
		"-c:v", "libwebp", // WebP encoder
		"-lossless", "0", // Lossy mode for smaller files
		"-q:v", "80", // Quality
		"-compression_level", "4", // Speed/quality balance
		"-f", "webp", // Output format
		tmpPath, // Seekable temp file: correct RIFF/VP8 sizes on the wire
	)
	cmd.Stdin = srcPipeReader

	// Capture stderr for diagnostics on failure
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if startErr := cmd.Start(); startErr != nil {
		log.Printf("[MEDIA STREAM] Failed to start ffmpeg: %v", startErr)
		srcPipeReader.Close()
		// Wait for pipe goroutine to finish
		<-pipeDone
		return false
	}

	// Add preload headers
	if cfg.EnablePreloading && index >= 0 && total > 0 && (section == SectionImages || section == SectionHManga) {
		addPreloadHeadersWithCount(c, "/api/media", sanitizedPath, section, bucket, index, total, preloadCount, nextPaths, prevPaths, width, height, dpr)
	}

	// Step 3: Wait for ffmpeg to finish and clean up.
	waitErr := cmd.Wait()
	if waitErr != nil {
		if ctx.Err() != nil {
			// Context cancellation (timeout or client disconnect) — expected
			debugLog("[MEDIA STREAM] ffmpeg cancelled for %s: ctx=%v cmd=%v", sanitizedPath, ctx.Err(), waitErr)
		} else {
			log.Printf("[MEDIA STREAM] ffmpeg exited with error for %s: %v (stderr: %s)", sanitizedPath, waitErr, stderr.String())
		}
	}

	// Close the pipe read end to unblock the pipe goroutine if it hasn't exited yet.
	// This is safe to call multiple times — io.PipeReader.Close returns an error
	// on second call but doesn't panic.
	srcPipeReader.Close()

	// Wait for the JPEG pipe goroutine to finish before returning.
	// This ensures we don't leak the goroutine.
	<-pipeDone

	// M2: never publish a truncated encode. If ffmpeg exited non-zero — the
	// RequestTimeoutSec kill, an encoder error, or a client disconnect
	// mid-write — tmpPath holds a partial WebP, and the RIFF/VP8 sizes the
	// seekable muxer wrote would be wrong. Serving it as a complete 200 gives
	// the browser a corrupt image with no fallback at all, so bail out here and
	// let the caller fall back to JPEG streaming.
	if waitErr != nil {
		log.Printf("[MEDIA STREAM] Not serving partial WebP for %s (ffmpeg exit %v, ctx=%v) — falling back to JPEG", sanitizedPath, waitErr, ctx.Err())
		return false
	}

	// Step 4: Read the seekable-muxed WebP and send it complete with
	// Content-Length. The seekable muxer writes correct RIFF/VP8 sizes, so no
	// header patching is needed.
	stdoutBytes, readErr := os.ReadFile(tmpPath)
	if readErr != nil {
		log.Printf("[MEDIA STREAM] Failed to read ffmpeg temp output for %s: %v", sanitizedPath, readErr)
		return false
	}

	if len(stdoutBytes) == 0 {
		log.Printf("[MEDIA STREAM] ffmpeg produced no output for %s (stderr: %s) — falling back to JPEG", sanitizedPath, stderr.String())
		return false
	}

	// Set Content-Type and headers.
	c.Header("Content-Type", "image/webp")
	c.Header("X-Cache", "MEMORY-STREAM-WEBP")
	c.Header("X-Image-Bucket", strconv.Itoa(bucket))
	c.Header("Cache-Control", cacheControl)
	c.Header("Content-Length", strconv.Itoa(len(stdoutBytes)))

	// Send the complete image. Content-Length matches the body exactly, so the
	// browser gets a deterministic, decodable response.
	if _, writeErr := c.Writer.Write(stdoutBytes); writeErr != nil {
		log.Printf("[MEDIA STREAM] Error writing WebP response for %s: %v", sanitizedPath, writeErr)
	}

	debugLog("Streamed responsive image (WebP via ffmpeg): original %s (%dx%d -> %dx%d, %d bytes)", sanitizedPath, origWidth, origHeight, newWidth, newHeight, len(stdoutBytes))
	return true
}

// ============================================================
// Server Metrics
// ============================================================

type ServerMetrics struct {
	RequestsTotal   atomic.Uint64
	RequestsActive  atomic.Int32
	ErrorsTotal     atomic.Uint64
	ThumbnailHits   atomic.Uint64
	ThumbnailMisses atomic.Uint64
	FilesScanned    atomic.Uint64
	startTime       time.Time
}

var metrics *ServerMetrics
var startTime time.Time

// ============================================================
// Log Ring Buffer (Console view data source)
// ============================================================

// logRing is a thread-safe io.Writer that tees log output into a fixed-size
// in-memory ring of recent lines. It wraps the real log destination (file,
// tray buffer, or stderr) so GET /api/logs can serve the last N lines of
// server output regardless of the logging mode in effect.
type logRing struct {
	mu    sync.Mutex
	buf   []byte    // partial line being accumulated
	lines [][]byte  // completed lines, oldest first
	next  int       // next write slot when full
	full  bool      // whether the ring has wrapped
	// seq is a monotonic count of completed lines ever stored (M5). The
	// polling cursor in GET /api/logs compares against this, so it must never
	// reset; deriving sequence numbers from ring position instead (the old
	// i+1) wrapped back to <=1000 once the ring filled, and every client whose
	// cursor was already at 1000 stopped seeing new lines forever.
	seq   int
	inner io.Writer // the real destination (file/buffer), nil for none
}

const logRingCapacity = 1000

var _logRing = &logRing{lines: make([][]byte, 0, logRingCapacity)}

// setLogRingInner sets the real destination the ring forwards to. Called
// whenever the mode-specific log redirection changes (daemon file, tray
// buffered writer, or default stderr).
func setLogRingInner(w io.Writer) {
	_logRing.mu.Lock()
	_logRing.inner = w
	_logRing.mu.Unlock()
}

// setLogRingOutput is the one-stop helper: swap the ring's inner writer AND
// install the ring as the log output. Used at every log.SetOutput site.
func setLogRingOutput(w io.Writer) {
	setLogRingInner(w)
	log.SetOutput(_logRing)
}

func (r *logRing) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	// Forward to the real destination first so file/console output stays
	// byte-identical to a non-ringed run.
	if r.inner != nil {
		_, _ = r.inner.Write(p)
	}

	// Accumulate into lines, splitting on newlines. A partial trailing line
	// stays in r.buf until its newline arrives (log lines are \n-terminated).
	r.buf = append(r.buf, p...)
	for {
		idx := bytes.IndexByte(r.buf, '\n')
		if idx < 0 {
			break
		}
		line := make([]byte, idx)
		copy(line, r.buf[:idx])
		r.buf = r.buf[idx+1:]
		if len(r.lines) < logRingCapacity {
			r.lines = append(r.lines, line)
		} else {
			r.lines[r.next] = line
			r.next = (r.next + 1) % logRingCapacity
			r.full = true
		}
		r.seq++ // M5: monotonic sequence, independent of ring position
	}
	// Guard against runaway partial lines (no newline ever arriving): cap the
	// buffer and flush it as a line anyway.
	if len(r.buf) > 64*1024 {
		line := make([]byte, len(r.buf))
		copy(line, r.buf)
		r.buf = r.buf[:0]
		if len(r.lines) < logRingCapacity {
			r.lines = append(r.lines, line)
		} else {
			r.lines[r.next] = line
			r.next = (r.next + 1) % logRingCapacity
			r.full = true
		}
		r.seq++ // M5: monotonic sequence, independent of ring position
	}
	return len(p), nil
}

// logRingSnapshot returns up to limit most-recent lines. When afterSeq > 0,
// only lines newer than the given sequence number are returned (polling
// cursor), along with the newest sequence number for the next poll.
func logRingSnapshot(afterSeq int, limit int) (lines []string, newest int) {
	_logRing.mu.Lock()
	defer _logRing.mu.Unlock()

	total := len(_logRing.lines)
	if total == 0 {
		return nil, afterSeq
	}
	// Sequence numbers (M5): monotonic across the process lifetime. Line i in
	// oldest→newest order carries seq = seq - total + i + 1, so the newest
	// line is always seq — and unlike the old i+1 scheme the numbers keep
	// climbing after the ring wraps, so a polling client's cursor never
	// becomes permanently "newest" and freeze the console. Before any wrap
	// (seq == total) this is exactly i+1, i.e. unchanged behaviour.
	type ringLine struct {
		text string
		seq  int
	}
	firstSeq := _logRing.seq - total + 1
	all := make([]ringLine, 0, total)
	for i := 0; i < total; i++ {
		idx := i
		if _logRing.full {
			idx = (_logRing.next + i) % total
		}
		all = append(all, ringLine{string(_logRing.lines[idx]), firstSeq + i})
	}
	if limit > 0 && len(all) > limit {
		all = all[len(all)-limit:]
	}
	out := make([]string, 0, len(all))
	for _, l := range all {
		if l.seq > afterSeq {
			out = append(out, l.text)
		}
	}
	return out, all[len(all)-1].seq
}

func NewServerMetrics() *ServerMetrics {
	return &ServerMetrics{
		startTime: time.Now(),
	}
}

func (m *ServerMetrics) RecordRequest() func() {
	m.RequestsTotal.Add(1)
	m.RequestsActive.Add(1)
	start := time.Now()

	return func() {
		m.RequestsActive.Add(-1)
		duration := time.Since(start)
		// Log slow requests. Read the lock-free debug flag instead of
		// snapshotting config under configMu on every request completion.
		if duration > 1*time.Second && debugMode.Load() {
			log.Printf("[SLOW] Request took %v", duration)
		}
	}
}

func (m *ServerMetrics) RecordError() {
	m.ErrorsTotal.Add(1)
}

func (m *ServerMetrics) GetStats() gin.H {
	// Store reference locally to avoid race condition
	tp := thumbnailPool
	thumbHits, thumbMisses := uint64(0), uint64(0)
	queueLen := 0
	if tp != nil {
		thumbHits, thumbMisses = tp.GetStats()
		queueLen = tp.QueueLen()
	}

	hitRate := float64(0)
	total := thumbHits + thumbMisses
	if total > 0 {
		hitRate = float64(thumbHits) / float64(total) * 100
	}

	return gin.H{
		"requests_total":      m.RequestsTotal.Load(),
		"requests_active":     m.RequestsActive.Load(),
		"errors_total":        m.ErrorsTotal.Load(),
		"thumbnail_hits":      thumbHits,
		"thumbnail_misses":    thumbMisses,
		"thumbnail_hit_rate":  fmt.Sprintf("%.2f%%", hitRate),
		"thumbnail_queue_len": queueLen,
		"files_scanned":       m.FilesScanned.Load(),
		"uptime":              time.Since(m.startTime).String(),
	}
}

func MetricsMiddleware(metrics *ServerMetrics) gin.HandlerFunc {
	return func(c *gin.Context) {
		done := metrics.RecordRequest()
		defer done()

		c.Next()

		// Track errors
		if c.Writer.Status() >= 400 {
			metrics.RecordError()
		}
	}
}

// ============================================================
// Security Functions
// ============================================================

// handleBulkTagUpdate implements POST /api/tags/bulk (dispatched from the
// /api/tags/*path catch-all).
func handleBulkTagUpdate(c *gin.Context, cfg *Config, db *InMemoryDB) {
	var req struct {
		Paths  []string `json:"paths"`
		Add    []string `json:"add,omitempty"`
		Remove []string `json:"remove,omitempty"`
		Set    []string `json:"set,omitempty"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": "Invalid request"})
		return
	}
	result := db.BulkUpdateTags(req.Paths, req.Add, req.Remove, req.Set)
	sectionsToSave := make(map[string]bool)
	for _, path := range req.Paths {
		if section := db.GetFileSection(path); section != "" {
			sectionsToSave[section] = true
		}
	}
	for section := range sectionsToSave {
		debouncedSaveIndex(cfg, db, section)
	}
	c.JSON(200, result)
}

// handleTagFlush implements POST /api/tags/flush (dispatched from the
// /api/tags/*path catch-all). Removes the given tags (or ALL tags if
// "all": true) from every file. Accepts an optional section query param to
// restrict the operation to one section. Body: { "tags": ["tag1","tag2"] }
// for a targeted flush, or { "all": true } for a full flush. An empty body or
// a malformed payload is rejected with 400 â€” we never infer flush-all from a
// missing/nil tags array, because that would turn any malformed request into
// a destructive global wipe.
func handleTagFlush(c *gin.Context, cfg *Config, db *InMemoryDB) {
	section := c.DefaultQuery("section", "")
	var req struct {
		Tags []string `json:"tags,omitempty"`
		All  bool     `json:"all,omitempty"`
	}
	// A body is required: we must not silently treat a missing or
	// malformed body as flush-all. ShouldBindJSON returns io.EOF for an
	// empty body, which we report as 400 so callers send an explicit
	// { "all": true } for a full flush.
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": "Invalid request body: send {\"tags\":[...]} for a targeted flush or {\"all\":true} to flush all tags"})
		return
	}

	// flushAll requires an explicit opt-in; a nil/empty tags array
	// without "all":true is a no-op error so a buggy client cannot
	// accidentally trigger a global wipe.
	flushAll := req.All
	if !flushAll && len(req.Tags) == 0 {
		c.JSON(400, gin.H{"error": "Either a non-empty tags array or {\"all\":true} is required"})
		return
	}

	log.Printf("[API] /api/tags/flush called from %s (section=%s, tags=%d, flushAll=%v)",
		c.ClientIP(), section, len(req.Tags), flushAll)

	result := db.FlushTags(req.Tags, section, flushAll)

	// Persist affected sections' indexes synchronously â€” this is a
	// destructive operation and the 200 response should imply durability.
	// debouncedSaveIndex could lose the change on an ungraceful shutdown
	// before its 5s timer fires.
	if section != "" {
		if err := saveSectionIndex(cfg, db, section); err != nil {
			log.Printf("[API] /api/tags/flush: failed to save index for %s: %v", section, err)
		}
	} else {
		for s := range cfg.Directories {
			if cfg.Directories[s] != "" {
				if err := saveSectionIndex(cfg, db, s); err != nil {
					log.Printf("[API] /api/tags/flush: failed to save index for %s: %v", s, err)
				}
			}
		}
	}
	c.JSON(200, result)
}

func SanitizePath(input string) (string, error) {
	// Remove null bytes
	input = strings.ReplaceAll(input, "\x00", "")

	// Normalize path separators to forward slashes first for consistent checking
	input = filepath.ToSlash(input)

	// Check for path-traversal components. We split into components and
	// reject any segment that is exactly ".." or "." â€” this blocks actual
	// traversal like "foo/../../etc" while allowing legitimate filenames
	// that contain ".." as a substring (e.g., "Super_Mario_Bros..png",
	// "foo..bar.png"). The previous strings.Contains(input, "..") check
	// was too broad and silently rejected those valid filenames with a
	// confusing "path traversal detected" error.
	for _, part := range strings.Split(input, "/") {
		if part == ".." || part == "." {
			return "", fmt.Errorf("path traversal detected")
		}
	}

	// Clean the path
	clean := filepath.Clean(input)

	// Check for absolute paths
	if filepath.IsAbs(clean) {
		return "", fmt.Errorf("absolute paths not allowed")
	}

	// Normalize back to forward slashes for consistent hashing and cache lookups.
	// filepath.Clean on Windows converts / to \, which would cause hash mismatches
	// between paths from the DB (forward slashes) and paths from URL requests
	// that pass through SanitizePath.
	clean = filepath.ToSlash(clean)

	// Reject suspicious patterns - only check for actual security threats
	suspicious := []string{
		"//", ".git", ".env", ".htaccess", ".htpasswd",
		".bashrc", ".profile", ".ssh", "etc/passwd", "etc/shadow",
	}
	lowerClean := strings.ToLower(clean)
	for _, pattern := range suspicious {
		if strings.Contains(lowerClean, pattern) {
			return "", fmt.Errorf("suspicious path pattern: %s", pattern)
		}
	}

	// Check for ~ only at start of path (home directory expansion attack)
	// Don't reject ~ in the middle of filenames (e.g., "~Ero Manga~")
	if strings.HasPrefix(clean, "~") {
		return "", fmt.Errorf("suspicious path pattern: leading tilde")
	}

	return clean, nil
}

// ValidateFileType checks if a file extension is allowed
func ValidateFileType(filename string) error {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(filename), "."))
	allowed := map[string]bool{
		"jpg": true, "jpeg": true, "png": true, "gif": true,
		"webp": true, "bmp": true, "svg": true, "mp4": true,
		"webm": true, "avi": true, "mov": true, "mkv": true,
	}
	if !allowed[ext] {
		return fmt.Errorf("file type not allowed: %s", ext)
	}
	return nil
}

// ============================================================
// Security Middleware
// ============================================================

func SecurityHeadersMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("X-Frame-Options", "DENY")
		c.Header("X-XSS-Protection", "1; mode=block")
		c.Header("Referrer-Policy", "strict-origin-when-cross-origin")
		c.Header("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob: https:; media-src 'self' blob:") // unsafe-inline required for SPA functionality
		c.Next()
	}
}

func MaxBodySize(maxBytes int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
		c.Next()
	}
}

// configuredSectionDir resolves a request's already-defaulted section to its
// configured library root (M4).
//
// ValidateSection deliberately passes an absent/empty ?section= through, and
// every media handler then substitutes its OWN default section. If that default
// has no configured directory, filepath.Join("", relPath) returns relPath
// unchanged — so the handler stats and serves files relative to the PROCESS
// WORKING DIRECTORY, exposing any media-extension file under the server's CWD
// (auth off: anyone; auth on: any signed-in user, since non-manga sections only
// need a session). Handlers must fail closed on an unconfigured section instead.
func configuredSectionDir(cfg *Config, section string) (string, bool) {
	dir := cfg.Directories[section]
	return dir, dir != ""
}

// MediaSafetyHeaders neutralizes the same-origin script-execution risk of
// serving library-authored SVG (H3).
//
// SVG is a real image format on these galleries, so it can't simply be
// blocked — but an SVG file dropped into a library directory is attacker-
// authored markup served from the app's own origin with the session cookie
// in scope. Opening such a URL top-level would otherwise run its script
// against the app (every POST here is cookie-authenticated).
//
// The document's own CSP is the standard mitigation and keeps normal use
// intact: an <img src=...> SVG never executes script, and an inline SVG
// preview is unaffected, while a top-level open gets script-src blocked
// entirely. Requests that navigate top-level (Sec-Fetch-Dest: document) are
// additionally downgraded to a download so nothing renders in the origin.
func MediaSafetyHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		if strings.HasSuffix(strings.ToLower(c.Param("path")), ".svg") {
			c.Header("X-Content-Type-Options", "nosniff")
			// No script-src at all (default-src 'none' covers it), no fetch,
			// no forms, no objects. Styling and data:/blob: images are allowed
			// so ordinary decorative SVGs still render.
			c.Header("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src data: blob:")
			c.Header("X-Frame-Options", "DENY")
			if strings.EqualFold(c.GetHeader("Sec-Fetch-Dest"), "document") {
				c.Header("Content-Disposition", "attachment")
			}
		}
		c.Next()
	}
}

func ValidateSection(cfg *Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		section := c.Param("section")
		if section == "" {
			section = c.Query("section")
		}

		if section == "" {
			c.Next()
			return
		}

		validSections := []string{SectionImages, SectionManga, SectionHManga}
		valid := false
		for _, s := range validSections {
			if s == section {
				valid = true
				break
			}
		}

		if !valid {
			c.JSON(400, gin.H{"error": "Invalid section"})
			c.Abort()
			return
		}

		if cfg.Directories[section] == "" {
			c.JSON(400, gin.H{"error": "Section not configured: " + section})
			c.Abort()
			return
		}

		c.Next()
	}
}

// SetupCORS returns explicit CORS configuration
func SetupCORS(cfg *Config) gin.HandlerFunc {
	port := cfg.Port
	if port == 0 {
		port = 3000
	}
	// Build localhost origins from the configured port so only the actual
	// listening port is allowed. Drop the hardcoded 8080 unless the server
	// happens to be configured to listen there too (which would be unusual â€”
	// 8080 is a common dev-server port and allowing it by default lets any
	// localhost:8080 site reach the API if the server is port-forwarded).
	origins := []string{
		fmt.Sprintf("http://localhost:%d", port),
		fmt.Sprintf("http://127.0.0.1:%d", port),
	}
	// If the config also explicitly listens on 8080 (e.g. a second instance),
	// allow it; otherwise don't.
	if port != 8080 {
		log.Printf("[CORS] Allowing localhost origins on port %d (8080 not auto-allowed)", port)
	}

	// Add configured origins from environment, but only if they are valid/safe
	if allowed := os.Getenv("ALLOWED_ORIGINS"); allowed != "" {
		for _, origin := range strings.Split(allowed, ",") {
			origin = strings.TrimSpace(origin)
			if isValidOrigin(origin) {
				origins = append(origins, origin)
			} else {
				log.Printf("[CORS WARNING] Rejecting unsafe origin: %s", origin)
			}
		}
	}

	config := cors.Config{
		AllowOrigins:     origins,
		AllowMethods:     []string{"GET", "POST", "HEAD", "OPTIONS"},
		AllowHeaders:     []string{"Origin", "Content-Type", "Accept", "Authorization"},
		ExposeHeaders:    []string{"Content-Length", "Content-Type", "X-Preload-Previous", "X-Preload-Next", "X-Preload-Previous-All", "X-Preload-Next-All", "Link", "X-Cache", "X-Image-Bucket", "X-File-Mtime"},
		AllowCredentials: true,
		MaxAge:           12 * time.Hour,
	}

	return cors.New(config)
}

// isValidOrigin validates that an origin is safe to add to CORS
// Only allows localhost/127.0.0.1, HTTPS URLs, or plain-http origins whose
// host is a private (RFC1918) IPv4 address — the LAN-trust deployment target.
// Wildcards and public http origins remain rejected.
func isValidOrigin(origin string) bool {
	// Must start with http:// or https://
	if !strings.HasPrefix(origin, "http://") && !strings.HasPrefix(origin, "https://") {
		return false
	}

	// Allow localhost and 127.0.0.1 on any port
	if strings.HasPrefix(origin, "http://localhost:") ||
		strings.HasPrefix(origin, "http://127.0.0.1:") ||
		strings.HasPrefix(origin, "https://localhost:") ||
		strings.HasPrefix(origin, "https://127.0.0.1:") {
		return true
	}

	// Private LAN IPs are acceptable over plain http: these origins are only
	// ever added when the admin EXPLICITLY lists them in ALLOWED_ORIGINS, and
	// home-server deployments (this project's target) serve LAN clients over
	// http. Anything not matching here must be https below.
	if strings.HasPrefix(origin, "http://") {
		host := strings.SplitN(strings.TrimPrefix(origin, "http://"), ":", 2)[0]
		host = strings.SplitN(host, "/", 2)[0] // strip trailing path, if any
		if ip := net.ParseIP(host); ip != nil && ip.IsPrivate() {
			return true
		}
		return false
	}

	// Only allow HTTPS for non-local origins
	if !strings.HasPrefix(origin, "https://") {
		return false
	}

	// Basic validation - must be a valid-looking HTTPS URL
	// Must have at least a domain (something after https://)
	if len(origin) <= len("https://") {
		return false
	}

	// Reject wildcards or patterns
	if strings.Contains(origin, "*") {
		return false
	}

	return true
}

// naturalCompare compares two strings using natural sort order.
// Numbers within strings are compared by their numeric value,
// so "chapter2" < "chapter10" (not lexicographic "chapter10" < "chapter2").
func naturalCompare(a, b string) bool {
	// Fast path: if strings are equal, a is not less than b
	if a == b {
		return false
	}

	i, j := 0, 0
	for i < len(a) && j < len(b) {
		ca, cb := a[i], b[j]

		// If both characters are digits, compare the full numeric runs
		if ca >= '0' && ca <= '9' && cb >= '0' && cb <= '9' {
			// Extract the full number from each string
			numA, lenA := extractNumber(a[i:])
			numB, lenB := extractNumber(b[j:])

			if numA != numB {
				return numA < numB
			}
			// Equal numbers: shorter representation comes first (e.g., "02" > "2")
			if lenA != lenB {
				return lenA < lenB
			}
			i += lenA
			j += lenB
			continue
		}

		// Compare characters case-insensitively
		la := strings.ToLower(string(ca))
		lb := strings.ToLower(string(cb))
		if la != lb {
			return la < lb
		}
		i++
		j++
	}

	// One string is a prefix of the other â€” shorter comes first
	return len(a) < len(b)
}

// extractNumber parses a leading numeric string and returns its value and length.
func extractNumber(s string) (int, int) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, 0
	}
	n, _ := strconv.Atoi(s[:i])
	return n, i
}

// ============================================================
// File Scanner
// ============================================================

var stopWords = map[string]bool{
	"of": true, "the": true, "is": true, "a": true, "and": true,
	"in": true, "on": true, "at": true, "to": true, "for": true,
	"with": true, "i": true, "you": true, "me": true, "my": true,
	"like": true, "has": true, "set": true, "love": true, "from": true,
	"some": true, "sexy": true, "be": true, "have": true, "edit": true,
	"so": true, "do": true, "etc": true, "png": true, "jpg": true,
	"jpeg": true, "mp4": true, "gif": true, "webm": true,
	"webp": true, "bmp": true, "svg": true, "avi": true,
	"mov": true, "mkv": true,
}

var mediaExts = map[string]bool{
	"jpg": true, "jpeg": true, "png": true, "gif": true,
	"webp": true, "bmp": true, "svg": true, "mp4": true,
	"webm": true, "avi": true, "mov": true, "mkv": true,
}

// archiveExts lists the compressed-archive extensions that trigger an
// h-manga "new archive" notification when added directly inside an artist
// directory. Kept separate from mediaExts so h-manga scanning can still
// treat archive files as inert (they aren't page images) while the
// notification layer recognizes them.
var archiveExts = map[string]bool{
	"zip": true,
	"cbz": true,
	"rar": true,
	"7z":  true,
}

// Pre-compiled regex patterns for ParseFilename and ParseFolderTags
var (
	regexPureNumber           = regexp.MustCompile(`^\d+$`)
	regexHashOrID             = regexp.MustCompile(`^[a-zA-Z0-9_]{6,}$`)
	regexContainsDigit        = regexp.MustCompile(`\d`)
	regexContainsAlpha        = regexp.MustCompile(`[a-zA-Z]`)
	regexLeadingNumber        = regexp.MustCompile(`^(\d+)`)
	regexLeadingDashes        = regexp.MustCompile(`^[-\s]+`)
	regexBracketFormat        = regexp.MustCompile(`^\[(.*?)\]\s*(.*)$`)
	regexSuffixFormat         = regexp.MustCompile(`^(.*?)\s*\[(.*?)\]$`)
	regexParenFormat          = regexp.MustCompile(`^(.*?)\s*\((.*?)\)$`)
	regexFolderTagNumberCheck = regexp.MustCompile(`^\d+([.,]\d+)?$`)
)

func IsMediaFile(name string) bool {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	return mediaExts[ext]
}

// IsArchiveFile reports whether name is a compressed archive (.zip / .cbz /
// .rar / .7z). Used by the h-manga notification system to fire a notification
// when an archive is added directly inside an artist directory. Archive files
// are NOT page images â€” IsMediaFile returns false for them â€” but the
// notification layer needs to recognize them so they're treated as events
// rather than silently skipped.
func IsArchiveFile(name string) bool {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	return archiveExts[ext]
}

func FilterTags(tags []string) []string {
	var filtered []string
	seen := make(map[string]bool)
	for _, t := range tags {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" || stopWords[t] || seen[t] {
			continue
		}
		if regexFolderTagNumberCheck.MatchString(t) {
			continue
		}
		seen[t] = true
		filtered = append(filtered, t)
	}
	return filtered
}

func ParseFilename(filename string, folderName string) (number *int, tags []string) {
	name := strings.TrimRight(strings.TrimSuffix(filename, filepath.Ext(filename)), ".")

	// Check for pure numbers pattern (e.g., "123.jpg")
	if regexPureNumber.MatchString(name) {
		n, _ := strconv.Atoi(name)
		return &n, []string{}
	}

	// Check for hash/ID pattern: alphanumeric 6+ chars with both digits and letters
	// Examples: a1b2c3d4e5, 123456_p0
	isHashOrID := regexHashOrID.MatchString(name) &&
		regexContainsDigit.MatchString(name) &&
		regexContainsAlpha.MatchString(name)

	if isHashOrID {
		// Just extract leading number, no tags
		if m := regexLeadingNumber.FindStringSubmatch(name); len(m) > 1 {
			n, _ := strconv.Atoi(m[1])
			return &n, []string{}
		}
		return nil, []string{}
	}

	isSpaceOrDash := func(r rune) bool { return r == ' ' || r == '-' }

	// Original logic: look for number prefix followed by tags
	if m := regexLeadingNumber.FindStringSubmatch(name); len(m) > 1 {
		n, _ := strconv.Atoi(m[1])
		number = &n
		rest := strings.TrimSpace(name[len(m[0]):])
		rest = regexLeadingDashes.ReplaceAllString(rest, "")
		if rest != "" {
			tags = strings.FieldsFunc(rest, isSpaceOrDash)
		}
	} else {
		// No number at all - treat entire filename as tags
		tags = strings.FieldsFunc(name, isSpaceOrDash)
	}

	filtered := FilterTags(tags)

	// Fallback: If no tags extracted, use folder name tags
	if len(filtered) == 0 && folderName != "" {
		filtered = ParseFolderTags(folderName)
	}

	return number, filtered
}

// ParseFolderTags extracts tags from a folder name
func ParseFolderTags(folderName string) []string {
	var extracted []string

	// Try bracket format: [Artist] Series
	if m := regexBracketFormat.FindStringSubmatch(folderName); len(m) > 2 {
		extracted = append(extracted, m[1], m[2])
	} else if m := regexSuffixFormat.FindStringSubmatch(folderName); len(m) > 2 {
		// Suffix format: Series [Artist]
		extracted = append(extracted, m[1], m[2])
	} else if m := regexParenFormat.FindStringSubmatch(folderName); len(m) > 2 {
		// Parentheses format: Series (Artist)
		extracted = append(extracted, m[1], m[2])
	} else {
		// Standard format: just the folder name
		extracted = append(extracted, folderName)
	}

	// Replace spaces/hyphens with underscores and filter
	var result []string
	for _, e := range extracted {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		// Replace spaces and hyphens with underscores
		e = strings.ReplaceAll(e, " ", "_")
		e = strings.ReplaceAll(e, "-", "_")
		result = append(result, e)
	}

	return FilterTags(result)
}

func ScanImages(ctx context.Context, dir string, db *InMemoryDB, section string) error {
	if _, err := os.Stat(dir); err != nil {
		log.Printf("[SCAN ERROR] Cannot access directory %s: %v", dir, err)
		return fmt.Errorf("cannot access directory: %w", err)
	}

	// Collect discovered files first, then splice them into the DB in a
	// single batched write at the end (db.SaveFiles). Go's sync.RWMutex is
	// write-preferring, so calling db.SaveFile per file here would hold the
	// write lock repeatedly throughout the walk and starve every reader
	// endpoint (/api/files, /api/folders, /api/tags, /api/tags/stats) for
	// the scan's entire duration â€” which is what hung the Tag Management
	// page while a scan was running. Batching collapses the reader-starvation
	// window to one brief splice at the end.
	var collected []MediaFile
	// H7: per-entry walk errors are swallowed below (they must not abort the
	// whole walk), so count them — otherwise a single unreadable subtree makes
	// the collected set silently incomplete, and the "replace the section"
	// splice at the end would remove every file under that subtree from the
	// gallery until some later scan happens to be fully clean.
	entryErrors := 0

	walkErr := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		// Check for context cancellation
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		if err != nil {
			entryErrors++
			log.Printf("[SCAN WARNING] Error accessing %s: %v", path, err)
			return nil
		}
		if info.IsDir() || !IsMediaFile(info.Name()) {
			return nil
		}

		rel, err := filepath.Rel(dir, path)
		if err != nil {
			log.Printf("[SCAN WARNING] Cannot compute relative path for %s: %v", path, err)
			return nil
		}
		rel = filepath.ToSlash(rel)
		fileType := "image"
		if isVideoFile(info.Name()) {
			fileType = "video"
		}

		pathTags := pathTagsFromDir(rel)
		folder := filepath.Base(filepath.Dir(path))
		num, tags := ParseFilename(info.Name(), folder)
		tags = append(pathTags, tags...)

		if fileType == "video" {
			tags = FilterTags([]string{folder})
		}

		// Debug logging for tag generation
		if len(tags) == 0 && num == nil {
			log.Printf("[TAG DEBUG] No tags for file: %s (folder: %s)", info.Name(), folder)
		}

		file := MediaFile{
			Path:     rel,
			Name:     info.Name(),
			Type:     fileType,
			Mtime:    info.ModTime().Unix(),
			Number:   num,
			Tags:     dedupeTags(tags),
			Section:  section,
			FileSize: info.Size(),
			FileHash: computeFileHash(path),
		}
		collected = append(collected, file)
		return nil
	})

	// H7: if the walk did not complete cleanly — a CIFS/NFS fault, a permission
	// error on one subtree, or the scan timeout firing partway through — the
	// collected set is only PART of the library. Replacing the section with it
	// would remove every file that was not reached (and, for a timeout, the
	// whole tail of the walk) until some future scan happens to be clean. Keep
	// the previous index and report the incomplete scan instead; the next clean
	// pass picks up real deletions.
	if walkErr != nil || entryErrors > 0 {
		if walkErr == nil {
			walkErr = fmt.Errorf("scan incomplete: %d path(s) could not be read", entryErrors)
		}
		log.Printf("[SCAN] %s: refusing to replace the index with a partial result (%d collected file(s), %d unreadable path(s), walk=%v) — previous index kept", section, len(collected), entryErrors, walkErr)
		return walkErr
	}

	// Snapshot the pre-scan path set so the splice below can report which
	// files are NEW (Console view / log tail feeds on these lines).
	prevPaths := make(map[string]bool)
	for _, f := range db.GetFilesBySection(section) {
		prevPaths[f.Path] = true
	}

	// Atomically replace the section's file set with the discovered files
	// under a single write-lock acquisition. ClearAndSaveFiles tears down the
	// old entries (tag associations, hash indexes) and rebuilds from
	// `collected` in one locked splice, so concurrent readers see either
	// the old set or the new set â€” never an empty window mid-scan. (The
	// previous flow called ClearSection first, leaving the section empty for
	// the entire walk; readers returned [] until the scan finished.) Even on
	// very large libraries this is a bounded O(n) in-memory operation (no
	// disk I/O â€” hashes were already computed during the walk), so the
	// reader-starvation window stays short.
	if len(collected) > 0 {
		db.ClearAndSaveFiles(section, collected)
		// Report newly discovered files (present now, absent before). Cap the
		// per-file listing so a first boot over a huge library doesn't flood
		// the Console view — the total line carries the aggregate.
		var added []string
		for _, f := range collected {
			if !prevPaths[f.Path] {
				added = append(added, f.Path)
			}
		}
		if len(added) > 0 {
			const maxListed = 20
			for i, p := range added {
				if i >= maxListed {
					log.Printf("[DISCOVERY] %s: %d new files total (%d more not listed)", section, len(added), len(added)-maxListed)
					break
				}
				log.Printf("[DISCOVERY] New file in %s: %s", section, p)
			}
		}
	} else {
		// No files discovered: still clear so the section reflects an empty
		// library rather than stale entries. ClearSection is fine here
		// because there's no follow-up insert to observe an empty gap
		// before (the section is genuinely empty on disk).
		db.ClearSection(section)
	}

	return walkErr
}

func ScanMangaStructure(dir string) []Series {
	var series []Series

	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		seriesPath := filepath.Join(dir, entry.Name())
		seriesObj := Series{Name: entry.Name(), Section: SectionManga}

		subEntries, _ := os.ReadDir(seriesPath)
		hasSubDirs := false
		for _, sub := range subEntries {
			if sub.IsDir() {
				hasSubDirs = true
				break
			}
		}

		var seriesMaxMtime int64
		if hasSubDirs {
			for _, sub := range subEntries {
				if !sub.IsDir() {
					continue
				}
				chapterPath := filepath.Join(seriesPath, sub.Name())
				result := collectImagesWithMtime(chapterPath, filepath.ToSlash(filepath.Join(entry.Name(), sub.Name())))
				if len(result.images) > 0 {
					seriesObj.Chapters = append(seriesObj.Chapters, Chapter{Name: sub.Name(), Images: result.images})
					if result.maxMtime > seriesMaxMtime {
						seriesMaxMtime = result.maxMtime
					}
				}
			}
		} else {
			result := collectImagesInDirWithMtime(seriesPath, filepath.ToSlash(entry.Name()))
			if len(result.images) > 0 {
				seriesObj.Chapters = append(seriesObj.Chapters, Chapter{Name: "Root", Images: result.images})
				seriesMaxMtime = result.maxMtime
			}
		}

		if len(seriesObj.Chapters) > 0 {
			sort.Slice(seriesObj.Chapters, func(i, j int) bool {
				return naturalCompare(seriesObj.Chapters[i].Name, seriesObj.Chapters[j].Name)
			})
			seriesObj.UpdatedAt = seriesMaxMtime
			series = append(series, seriesObj)
		}
	}

	sort.Slice(series, func(i, j int) bool {
		if series[i].UpdatedAt != series[j].UpdatedAt {
			return series[i].UpdatedAt > series[j].UpdatedAt
		}
		return naturalCompare(series[i].Name, series[j].Name)
	})

	return series
}

func ScanHMangaStructure(dir string) []Series {
	var books []Series

	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		bookPath := filepath.Join(dir, entry.Name())
		bookObj := Series{Name: entry.Name(), Section: SectionHManga}

		subEntries, _ := os.ReadDir(bookPath)
		hasSubDirs := false
		var rootImages []ImageRef
		var rootMaxMtime int64

		for _, sub := range subEntries {
			if sub.IsDir() {
				hasSubDirs = true
			} else if IsMediaFile(sub.Name()) {
				imgRef := ImageRef{
					Name: sub.Name(),
					Path: filepath.ToSlash(filepath.Join(entry.Name(), sub.Name())),
				}
				if info, err := sub.Info(); err == nil {
					t := info.ModTime().Unix()
					imgRef.Mtime = t
					if t > rootMaxMtime {
						rootMaxMtime = t
					}
				}
				rootImages = append(rootImages, imgRef)
			}
		}

		var bookMaxMtime int64
		if rootMaxMtime > bookMaxMtime {
			bookMaxMtime = rootMaxMtime
		}

		if hasSubDirs {
			for _, sub := range subEntries {
				if !sub.IsDir() {
					continue
				}
				chapterPath := filepath.Join(bookPath, sub.Name())
				result := collectImagesWithMtime(chapterPath, filepath.ToSlash(filepath.Join(entry.Name(), sub.Name())))
				if len(result.images) > 0 {
					bookObj.Chapters = append(bookObj.Chapters, Chapter{Name: sub.Name(), Images: result.images})
					if result.maxMtime > bookMaxMtime {
						bookMaxMtime = result.maxMtime
					}
				}
			}
			sort.Slice(rootImages, func(i, j int) bool {
				return naturalCompare(rootImages[i].Name, rootImages[j].Name)
			})
			if len(rootImages) > 0 {
				bookObj.Chapters = append([]Chapter{{Name: "Root", Images: rootImages}}, bookObj.Chapters...)
			}
		} else if len(rootImages) > 0 {
			bookObj.Chapters = append(bookObj.Chapters, Chapter{Name: entry.Name(), Images: rootImages})
		}

		if len(bookObj.Chapters) > 0 {
			if len(bookObj.Chapters) > 1 && bookObj.Chapters[0].Name == "Root" {
				sort.Slice(bookObj.Chapters[1:], func(i, j int) bool {
					return naturalCompare(bookObj.Chapters[1:][i].Name, bookObj.Chapters[1:][j].Name)
				})
			} else {
				sort.Slice(bookObj.Chapters, func(i, j int) bool {
					return naturalCompare(bookObj.Chapters[i].Name, bookObj.Chapters[j].Name)
				})
			}
			bookObj.UpdatedAt = bookMaxMtime
			books = append(books, bookObj)
		}
	}

	sort.Slice(books, func(i, j int) bool {
		if books[i].UpdatedAt != books[j].UpdatedAt {
			return books[i].UpdatedAt > books[j].UpdatedAt
		}
		return naturalCompare(books[i].Name, books[j].Name)
	})

	return books
}

const maxImageDepth = 10

type collectResult struct {
	images   []ImageRef
	maxMtime int64
}

func collectImagesWithMtime(dirPath, relPrefix string) collectResult {
	return collectImagesRecursiveWithMtime(dirPath, relPrefix, 0)
}

func collectImagesRecursiveWithMtime(dirPath, relPrefix string, depth int) collectResult {
	if depth > maxImageDepth {
		log.Printf("[WARN] Maximum recursion depth (%d) exceeded at %s, stopping", maxImageDepth, dirPath)
		return collectResult{}
	}
	var results []ImageRef
	var maxMtime int64
	entries, _ := os.ReadDir(dirPath)
	for _, entry := range entries {
		if entry.IsDir() {
			sub := collectImagesRecursiveWithMtime(filepath.Join(dirPath, entry.Name()), filepath.ToSlash(filepath.Join(relPrefix, entry.Name())), depth+1)
			results = append(results, sub.images...)
			if sub.maxMtime > maxMtime {
				maxMtime = sub.maxMtime
			}
		} else if IsMediaFile(entry.Name()) {
			imgRef := ImageRef{Name: entry.Name(), Path: filepath.ToSlash(filepath.Join(relPrefix, entry.Name()))}
			if info, err := entry.Info(); err == nil {
				t := info.ModTime().Unix()
				imgRef.Mtime = t
				if t > maxMtime {
					maxMtime = t
				}
			}
			results = append(results, imgRef)
		}
	}
	sort.Slice(results, func(i, j int) bool {
		return naturalCompare(results[i].Name, results[j].Name)
	})
	return collectResult{images: results, maxMtime: maxMtime}
}

func collectImagesInDirWithMtime(dirPath, relPrefix string) collectResult {
	var results []ImageRef
	var maxMtime int64
	entries, _ := os.ReadDir(dirPath)
	for _, entry := range entries {
		if !entry.IsDir() && IsMediaFile(entry.Name()) {
			imgRef := ImageRef{Name: entry.Name(), Path: filepath.ToSlash(filepath.Join(relPrefix, entry.Name()))}
			if info, err := entry.Info(); err == nil {
				t := info.ModTime().Unix()
				imgRef.Mtime = t
				if t > maxMtime {
					maxMtime = t
				}
			}
			results = append(results, imgRef)
		}
	}
	sort.Slice(results, func(i, j int) bool {
		return naturalCompare(results[i].Name, results[j].Name)
	})
	return collectResult{images: results, maxMtime: maxMtime}
}

// mergeConfig merges non-zero values from fileCfg into baseCfg
// rawFileConfig mirrors Config but uses *bool pointer fields for booleans
// that must distinguish "field omitted in JSON" (nil pointer) from "field
// explicitly set to false" (non-nil pointer with value false). This lets
// mergeConfig preserve the DefaultConfig value when a boolean is omitted,
// while still allowing an explicit false to override a true default.
//
// Only the boolean fields that have non-false defaults need pointer types;
// the rest mirror Config exactly (zero-value means "not set", matching the
// existing mergeConfig semantics). The json tags intentionally match Config
// so the on-disk format is unchanged.
type rawFileConfig struct {
	Port                       int               `json:"port"`
	Directories                map[string]string `json:"directories"`
	ThumbnailDir               string            `json:"thumbnail_dir"`
	WatchDirectories           *bool             `json:"watch_directories"`
	Mode                       string            `json:"mode"`
	RateLimitRPS               int               `json:"rate_limit_rps"`
	RateLimitBurst             int               `json:"rate_limit_burst"`
	MaxConcurrent              int               `json:"max_concurrent"`
	ConnLimitAcquireTimeoutSec int               `json:"conn_limit_acquire_timeout_sec"`
	ThumbnailWorkers           int               `json:"thumbnail_workers"`
	ThumbScaleFactor           float64           `json:"thumb_scale_factor"`
	ThumbMaxWidth              int               `json:"thumb_max_width"`
	ThumbMaxHeight             int               `json:"thumb_max_height"`
	RequestTimeoutSec          int               `json:"request_timeout_sec"`
	MaxRequestMB               int               `json:"max_request_mb"`
	TrustedProxies             []string          `json:"trusted_proxies"`
	MaxThumbnailMB             int               `json:"max_thumbnail_mb"`
	ThumbnailCacheMB           *int              `json:"thumbnail_cache_mb"` // pointer so an explicit 0 (unlimited) overrides the default
	WriteTimeoutSec            int               `json:"write_timeout_sec"`
	MinWriteRateBytes          int               `json:"min_write_rate_bytes"`
	ResponsiveBuckets          []int             `json:"responsive_buckets"`
	EnablePreloading           *bool             `json:"enable_preloading"`
	PreloadDesktopDefault      int               `json:"preload_desktop_default"`
	PreloadMobileDefault       int               `json:"preload_mobile_default"`
	MaxPreloadCount            int               `json:"max_preload_count"`
	RescanIntervalSec          int               `json:"rescan_interval_sec"`
	IndexPath                  string            `json:"index_path"`
	IndexOnStartup             string            `json:"index_on_startup"`
	Gotify                     rawGotifyConfig   `json:"gotify"`
	Discord                    rawDiscordConfig  `json:"discord"`
	Auth                       rawAuthConfig     `json:"auth"`
}

// rawAuthConfig mirrors AuthConfig with *bools for Enabled/AllowRegistration.
type rawAuthConfig struct {
	Enabled           *bool  `json:"enabled"`
	AllowRegistration *bool  `json:"allow_registration"`
	SecureCookies     *bool  `json:"secure_cookies"`
	AdminListenAddr   string `json:"admin_listen_addr"`
}

// rawGotifyConfig mirrors GotifyConfig with a *bool for Enabled.
type rawGotifyConfig struct {
	Enabled         *bool  `json:"enabled"`
	ServerURL       string `json:"server_url"`
	BinaryPath      string `json:"binary_path"`
	Port            int    `json:"port"`
	AdminUser       string `json:"admin_user"`
	AdminPass       string `json:"admin_pass"`
	AppToken        string `json:"app_token"`
	DataDir         string `json:"data_dir"`
	CooldownSec     int    `json:"cooldown_sec"`
	DefaultPriority int    `json:"default_priority"`
}

func mergeConfig(baseCfg *Config, fileCfg *rawFileConfig) {
	if fileCfg.Port != 0 {
		baseCfg.Port = fileCfg.Port
		log.Printf("[CONFIG] Port from file: %d", fileCfg.Port)
	}
	for k, v := range fileCfg.Directories {
		if v != "" {
			baseCfg.Directories[k] = v
			log.Printf("[CONFIG] Directory %s from file: %s", k, v)
		}
	}
	if fileCfg.Mode != "" {
		baseCfg.Mode = fileCfg.Mode
		log.Printf("[CONFIG] Mode from file: %s", fileCfg.Mode)
	}
	if fileCfg.RateLimitRPS != 0 {
		baseCfg.RateLimitRPS = fileCfg.RateLimitRPS
		log.Printf("[CONFIG] RateLimitRPS from file: %d", fileCfg.RateLimitRPS)
	}
	if fileCfg.RateLimitBurst != 0 {
		baseCfg.RateLimitBurst = fileCfg.RateLimitBurst
		log.Printf("[CONFIG] RateLimitBurst from file: %d", fileCfg.RateLimitBurst)
	}
	if fileCfg.MaxConcurrent != 0 {
		baseCfg.MaxConcurrent = fileCfg.MaxConcurrent
		log.Printf("[CONFIG] MaxConcurrent from file: %d", fileCfg.MaxConcurrent)
	}
	if fileCfg.ConnLimitAcquireTimeoutSec != 0 {
		baseCfg.ConnLimitAcquireTimeoutSec = fileCfg.ConnLimitAcquireTimeoutSec
		log.Printf("[CONFIG] ConnLimitAcquireTimeoutSec from file: %d", fileCfg.ConnLimitAcquireTimeoutSec)
	}
	if fileCfg.ThumbnailWorkers != 0 {
		baseCfg.ThumbnailWorkers = fileCfg.ThumbnailWorkers
		log.Printf("[CONFIG] ThumbnailWorkers from file: %d", fileCfg.ThumbnailWorkers)
	}
	if fileCfg.ThumbScaleFactor != 0 {
		baseCfg.ThumbScaleFactor = fileCfg.ThumbScaleFactor
		log.Printf("[CONFIG] ThumbScaleFactor from file: %.2f", fileCfg.ThumbScaleFactor)
	}
	if fileCfg.ThumbMaxWidth != 0 {
		baseCfg.ThumbMaxWidth = fileCfg.ThumbMaxWidth
		log.Printf("[CONFIG] ThumbMaxWidth from file: %d", fileCfg.ThumbMaxWidth)
	}
	if fileCfg.ThumbMaxHeight != 0 {
		baseCfg.ThumbMaxHeight = fileCfg.ThumbMaxHeight
		log.Printf("[CONFIG] ThumbMaxHeight from file: %d", fileCfg.ThumbMaxHeight)
	}
	if fileCfg.RequestTimeoutSec != 0 {
		baseCfg.RequestTimeoutSec = fileCfg.RequestTimeoutSec
		log.Printf("[CONFIG] RequestTimeoutSec from file: %d", fileCfg.RequestTimeoutSec)
	}
	if fileCfg.MaxRequestMB != 0 {
		baseCfg.MaxRequestMB = fileCfg.MaxRequestMB
		log.Printf("[CONFIG] MaxRequestMB from file: %d", fileCfg.MaxRequestMB)
	}
	if fileCfg.MaxThumbnailMB != 0 {
		baseCfg.MaxThumbnailMB = fileCfg.MaxThumbnailMB
		log.Printf("[CONFIG] MaxThumbnailMB from file: %d", fileCfg.MaxThumbnailMB)
	}
	// Pointer field: an explicit 0 means "unlimited", so only the pointer-nil
	// case falls back to the default.
	if fileCfg.ThumbnailCacheMB != nil {
		baseCfg.ThumbnailCacheMB = *fileCfg.ThumbnailCacheMB
		log.Printf("[CONFIG] ThumbnailCacheMB from file: %d", *fileCfg.ThumbnailCacheMB)
	}
	if fileCfg.WriteTimeoutSec != 0 {
		baseCfg.WriteTimeoutSec = fileCfg.WriteTimeoutSec
		log.Printf("[CONFIG] WriteTimeoutSec from file: %d", fileCfg.WriteTimeoutSec)
	}
	if fileCfg.MinWriteRateBytes != 0 {
		baseCfg.MinWriteRateBytes = fileCfg.MinWriteRateBytes
		log.Printf("[CONFIG] MinWriteRateBytes from file: %d", fileCfg.MinWriteRateBytes)
	}
	if len(fileCfg.TrustedProxies) > 0 {
		baseCfg.TrustedProxies = fileCfg.TrustedProxies
		log.Printf("[CONFIG] TrustedProxies from file: %v", fileCfg.TrustedProxies)
	}
	if len(fileCfg.ResponsiveBuckets) > 0 {
		baseCfg.ResponsiveBuckets = fileCfg.ResponsiveBuckets
		log.Printf("[CONFIG] ResponsiveBuckets from file: %v", fileCfg.ResponsiveBuckets)
	}
	if fileCfg.EnablePreloading != nil {
		baseCfg.EnablePreloading = *fileCfg.EnablePreloading
		log.Printf("[CONFIG] EnablePreloading from file: %v", *fileCfg.EnablePreloading)
	}
	if fileCfg.PreloadDesktopDefault != 0 {
		baseCfg.PreloadDesktopDefault = fileCfg.PreloadDesktopDefault
		log.Printf("[CONFIG] PreloadDesktopDefault from file: %d", fileCfg.PreloadDesktopDefault)
	}
	if fileCfg.PreloadMobileDefault != 0 {
		baseCfg.PreloadMobileDefault = fileCfg.PreloadMobileDefault
		log.Printf("[CONFIG] PreloadMobileDefault from file: %d", fileCfg.PreloadMobileDefault)
	}
	if fileCfg.MaxPreloadCount != 0 {
		baseCfg.MaxPreloadCount = fileCfg.MaxPreloadCount
		log.Printf("[CONFIG] MaxPreloadCount from file: %d", fileCfg.MaxPreloadCount)
	}
	// WatchDirectories is a bool with a true default â€” only override the
	// default when the file explicitly sets it (pointer non-nil), so an
	// omitted field preserves true while "watch_directories": false correctly
	// disables watching.
	if fileCfg.WatchDirectories != nil {
		baseCfg.WatchDirectories = *fileCfg.WatchDirectories
		log.Printf("[CONFIG] WatchDirectories from file: %v", *fileCfg.WatchDirectories)
	}
	if fileCfg.RescanIntervalSec != 0 {
		baseCfg.RescanIntervalSec = fileCfg.RescanIntervalSec
		log.Printf("[CONFIG] RescanIntervalSec from file: %d", fileCfg.RescanIntervalSec)
	}
	if fileCfg.ThumbnailDir != "" {
		baseCfg.ThumbnailDir = fileCfg.ThumbnailDir
		log.Printf("[CONFIG] ThumbnailDir from file: %s", fileCfg.ThumbnailDir)
	}
	if fileCfg.IndexPath != "" {
		baseCfg.IndexPath = fileCfg.IndexPath
		log.Printf("[CONFIG] IndexPath from file: %s", fileCfg.IndexPath)
	}
	if fileCfg.IndexOnStartup != "" {
		baseCfg.IndexOnStartup = fileCfg.IndexOnStartup
		log.Printf("[CONFIG] IndexOnStartup from file: %s", fileCfg.IndexOnStartup)
	}
	if fileCfg.Gotify.Enabled != nil {
		baseCfg.Gotify.Enabled = *fileCfg.Gotify.Enabled
		log.Printf("[CONFIG] Gotify.Enabled from file: %v", *fileCfg.Gotify.Enabled)
	}
	if fileCfg.Gotify.ServerURL != "" {
		baseCfg.Gotify.ServerURL = fileCfg.Gotify.ServerURL
		log.Printf("[CONFIG] Gotify.ServerURL from file: %s", fileCfg.Gotify.ServerURL)
	}
	if fileCfg.Gotify.BinaryPath != "" {
		baseCfg.Gotify.BinaryPath = fileCfg.Gotify.BinaryPath
		log.Printf("[CONFIG] Gotify.BinaryPath from file: %s", fileCfg.Gotify.BinaryPath)
	}
	if fileCfg.Gotify.Port != 0 {
		baseCfg.Gotify.Port = fileCfg.Gotify.Port
		log.Printf("[CONFIG] Gotify.Port from file: %d", fileCfg.Gotify.Port)
	}
	if fileCfg.Gotify.AdminUser != "" {
		baseCfg.Gotify.AdminUser = fileCfg.Gotify.AdminUser
	}
	if fileCfg.Gotify.AdminPass != "" {
		baseCfg.Gotify.AdminPass = fileCfg.Gotify.AdminPass
	}
	if fileCfg.Gotify.AppToken != "" {
		baseCfg.Gotify.AppToken = fileCfg.Gotify.AppToken
		log.Printf("[CONFIG] Gotify.AppToken from file: (configured)")
	}
	if fileCfg.Gotify.DataDir != "" {
		baseCfg.Gotify.DataDir = fileCfg.Gotify.DataDir
		log.Printf("[CONFIG] Gotify.DataDir from file: %s", fileCfg.Gotify.DataDir)
	}
	if fileCfg.Gotify.CooldownSec != 0 {
		baseCfg.Gotify.CooldownSec = fileCfg.Gotify.CooldownSec
		log.Printf("[CONFIG] Gotify.CooldownSec from file: %d", fileCfg.Gotify.CooldownSec)
	}
	if fileCfg.Gotify.DefaultPriority != 0 {
		baseCfg.Gotify.DefaultPriority = fileCfg.Gotify.DefaultPriority
		log.Printf("[CONFIG] Gotify.DefaultPriority from file: %d", fileCfg.Gotify.DefaultPriority)
	}
	if fileCfg.Discord.Enabled != nil {
		baseCfg.Discord.Enabled = *fileCfg.Discord.Enabled
		log.Printf("[CONFIG] Discord.Enabled from file: %v", *fileCfg.Discord.Enabled)
	}
	if fileCfg.Discord.BotToken != "" {
		baseCfg.Discord.BotToken = fileCfg.Discord.BotToken
		log.Printf("[CONFIG] Discord.BotToken from file: (configured)")
	}
	if fileCfg.Discord.RecipientID != "" {
		baseCfg.Discord.RecipientID = fileCfg.Discord.RecipientID
		log.Printf("[CONFIG] Discord.RecipientID from file: %s", fileCfg.Discord.RecipientID)
	}
	if fileCfg.Discord.CooldownSec != 0 {
		baseCfg.Discord.CooldownSec = fileCfg.Discord.CooldownSec
		log.Printf("[CONFIG] Discord.CooldownSec from file: %d", fileCfg.Discord.CooldownSec)
	}
	if fileCfg.Auth.Enabled != nil {
		baseCfg.Auth.Enabled = *fileCfg.Auth.Enabled
		log.Printf("[CONFIG] Auth.Enabled from file: %v", *fileCfg.Auth.Enabled)
	}
	if fileCfg.Auth.AllowRegistration != nil {
		baseCfg.Auth.AllowRegistration = *fileCfg.Auth.AllowRegistration
		log.Printf("[CONFIG] Auth.AllowRegistration from file: %v", *fileCfg.Auth.AllowRegistration)
	}
	if fileCfg.Auth.SecureCookies != nil {
		baseCfg.Auth.SecureCookies = *fileCfg.Auth.SecureCookies
		log.Printf("[CONFIG] Auth.SecureCookies from file: %v", *fileCfg.Auth.SecureCookies)
	}
	if fileCfg.Auth.AdminListenAddr != "" {
		baseCfg.Auth.AdminListenAddr = fileCfg.Auth.AdminListenAddr
		log.Printf("[CONFIG] Auth.AdminListenAddr from file: %s", fileCfg.Auth.AdminListenAddr)
	}
}

// resolveRelativeToExe resolves a relative path to be relative to the
// executable's directory instead of the current working directory.
// Absolute paths are returned unchanged.
// This ensures config paths like "./index" always resolve next to the exe,
// regardless of what directory the user runs the exe from.
func resolveRelativeToExe(path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(exeRelativeBaseDir, path)
}

// pathToExeRelative converts an absolute path back to a relative path
// relative to the executable directory. If the path is not under the exe
// directory, it is returned unchanged. Relative paths are returned unchanged.
func pathToExeRelative(path string) string {
	if path == "" || !filepath.IsAbs(path) {
		return path
	}
	rel, err := filepath.Rel(exeRelativeBaseDir, path)
	if err != nil {
		return path // can't make relative, return as-is
	}
	return rel
}

// ============================================================
// Main
// ============================================================

func main() {
	configPath := flag.String("config", "config.json", "Config file path")
	port := flag.Int("port", 3000, "Server port")
	daemon := flag.Bool("daemon", false, "Run in background mode")
	logfile := flag.String("logfile", "", "Log file path (required with -daemon)")
	skipDeps := flag.Bool("skip-deps", false, "Skip dependency check and installation")
	noTray := flag.Bool("notray", false, "Disable system tray icon (run as console app)")
	flag.Parse()

	// Capture all log output into a ring buffer for the tag-management
	// Console view (GET /api/logs). Installed before any mode-specific log
	// redirection so it captures daemon/tray/console output alike: the ring
	// forwards to whichever destination each mode installs via
	// setLogRingOutput (console mode forwards to stderr).
	setLogRingOutput(os.Stderr)

	// Handle daemon mode
	if *daemon {
		if *logfile == "" {
			fmt.Fprintln(os.Stderr, "Error: -logfile is required when using -daemon")
			os.Exit(1)
		}

		// Open log file
		f, err := os.OpenFile(*logfile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error opening log file: %v\n", err)
			os.Exit(1)
		}
		defer f.Close()

		// Redirect stdout and stderr to log file. The ring stays installed as
		// the log output; the buffer becomes its forwarding target. The old
		// unbuffered pass-through made every log line (including the 401
		// reject path, under the ring's mutex) a blocking write() syscall —
		// a cookie-spamming client serialized every logging handler behind
		// raw syscalls. Tray mode already buffers; daemon mode now does too,
		// with a 1s flush so tail/crash visibility stays reasonable.
		daemonLogBuf := newSyncBufferedWriter(f, 64*1024)
		setLogRingOutput(daemonLogBuf)
		os.Stdout = f
		os.Stderr = f

		daemonLogFlushStop := make(chan struct{})
		daemonLogFlushDone := make(chan struct{})
		go func() {
			t := time.NewTicker(time.Second)
			defer t.Stop()
			for {
				select {
				case <-t.C:
					_ = daemonLogBuf.Flush()
				case <-daemonLogFlushStop:
					_ = daemonLogBuf.Flush()
					close(daemonLogFlushDone)
					return
				}
			}
		}()
		defer func() { close(daemonLogFlushStop); <-daemonLogFlushDone }() // runs before f.Close (LIFO)

		log.Printf("[DAEMON] Server started in daemon mode, logging to %s", *logfile)
	}

	// In tray mode the executable is built as a GUI-subsystem binary
	// (-H windowsgui) so there is no console window â€” os.Stdout/os.Stderr
	// are invalid and log output would be lost. Redirect logs to a file
	// next to the executable so tray-mode operation is still observable.
	// Daemon mode already redirected above; -notray keeps the console.
	useTrayEarly := !*daemon && !*noTray
	if useTrayEarly {
		trayLogPath := resolveRelativeToExe("server.log")
		// Size-based rotation: if the existing log exceeds the cap, roll it
		// to server.log.old so it can't grow unbounded across deploys/restarts.
		const logCapBytes = 10 * 1024 * 1024 // 10 MB
		if info, err := os.Stat(trayLogPath); err == nil && info.Size() >= logCapBytes {
			_ = os.Rename(trayLogPath, trayLogPath+".old")
		}
		// 0600: the log contains client IPs (from the rate-limit middleware)
		// and server paths, so it must not be world-readable/writable.
		if f, err := os.OpenFile(trayLogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600); err == nil {
			trayLogFile = f
			// Buffer log writes behind a thread-safe wrapper so the periodic
			// flush goroutine, log.Printf callers, and gin's logger can all use
			// it concurrently without racing on bufio.Writer internals. The
			// underlying writer is swappable so showConsoleWindow can attach the
			// on-demand console (via MultiWriter) while keeping the buffer.
			trayLogWriter = newSyncBufferedWriter(f, 8*1024)
			setLogRingOutput(trayLogWriter)
			// os.Stdout/Stderr remain the raw file for non-log writes (rare, e.g.
			// direct fmt.Fprintf(os.Stdout,...)). gin's per-request logger is
			// routed through the buffer explicitly in the router setup below via
			// gin.LoggerWithWriter(trayLogWriter), so request logs are coalesced.
			os.Stdout = f
			os.Stderr = f
			// Periodic flush + a final flush on shutdown keep the buffer from
			// sitting with unflushed data. The goroutine owns the final flush;
			// the defer signals it and WAITS for it to finish before closing,
			// so there is no concurrent double-Flush on shutdown.
			flushStop := make(chan struct{})
			flushDone := make(chan struct{})
			go func() {
				ticker := time.NewTicker(1 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-ticker.C:
						_ = trayLogWriter.Flush()
					case <-flushStop:
						_ = trayLogWriter.Flush()
						close(flushDone)
						return
					}
				}
			}()
			defer func() {
				close(flushStop) // tell the goroutine to do the final flush
				<-flushDone      // wait until it has flushed and returned
				f.Close()        // no more writers; safe to close the file
			}()
			log.Printf("[TRAY] Tray mode â€” logs redirected to %s", trayLogPath)
		}
	}

	// Initialize start time for uptime tracking
	startTime = time.Now()

	// Start with default config
	cfg := DefaultConfig()
	currentConfig = cfg
	cfg.Port = *port

	// Resolve config path relative to executable if it's a relative path.
	// This ensures the config file is found next to the exe regardless of CWD.
	resolvedConfigPath := *configPath
	if resolvedConfigPath != "" && !filepath.IsAbs(resolvedConfigPath) {
		resolvedConfigPath = resolveRelativeToExe(resolvedConfigPath)
	}
	configFilePath = resolvedConfigPath

	// Load config from file
	if resolvedConfigPath != "" {
		data, err := os.ReadFile(resolvedConfigPath)
		if err == nil {
			// Unmarshal into a raw struct with *bool pointer fields so we can
			// distinguish "field omitted" (nil) from "field explicitly false".
			// mergeConfig only overrides the default when the pointer is non-nil.
			var raw rawFileConfig
			if err := json.Unmarshal(data, &raw); err == nil {
				log.Printf("[CONFIG] Loaded config from %s", resolvedConfigPath)
				mergeConfig(cfg, &raw)
			} else {
				// Previously silent: an unreadable/invalid config file (e.g.
				// UTF-8 BOM from PowerShell editors) fell back to all defaults
				// with no indication the user's settings were ignored.
				log.Printf("[CONFIG ERROR] Failed to parse %s: %v - continuing with defaults", resolvedConfigPath, err)
			}
		} else {
			log.Printf("[CONFIG] Could not read config file %s: %v", resolvedConfigPath, err)
		}
	}

	// Command line port override
	if *port != 3000 {
		cfg.Port = *port
		log.Printf("[CONFIG] Port overridden by command line: %d", cfg.Port)
	}

	// Environment variables override everything
	if imagesDir := os.Getenv("MV_IMAGES_DIR"); imagesDir != "" {
		cfg.Directories[SectionImages] = imagesDir
		log.Printf("[CONFIG] Directory images from env: %s", imagesDir)
	}
	if mangaDir := os.Getenv("MV_MANGA_DIR"); mangaDir != "" {
		cfg.Directories[SectionManga] = mangaDir
		log.Printf("[CONFIG] Directory manga from env: %s", mangaDir)
	}
	if hMangaDir := os.Getenv("MV_HMANGA_DIR"); hMangaDir != "" {
		cfg.Directories[SectionHManga] = hMangaDir
		log.Printf("[CONFIG] Directory h-manga from env: %s", hMangaDir)
	}

	// Resolve relative paths to be relative to the executable directory,
	// not the current working directory. This ensures consistent behavior
	// regardless of where the user runs the exe from.
	if cfg.ThumbnailDir != "" {
		cfg.ThumbnailDir = resolveRelativeToExe(cfg.ThumbnailDir)
		log.Printf("[CONFIG] ThumbnailDir resolved to: %s", cfg.ThumbnailDir)
	}
	if cfg.IndexPath != "" {
		cfg.IndexPath = resolveRelativeToExe(cfg.IndexPath)
		log.Printf("[CONFIG] IndexPath resolved to: %s", cfg.IndexPath)
	}
	if cfg.Gotify.DataDir != "" {
		cfg.Gotify.DataDir = resolveRelativeToExe(cfg.Gotify.DataDir)
		log.Printf("[CONFIG] Gotify.DataDir resolved to: %s", cfg.Gotify.DataDir)
	}
	if cfg.Gotify.BinaryPath != "" {
		cfg.Gotify.BinaryPath = resolveRelativeToExe(cfg.Gotify.BinaryPath)
		log.Printf("[CONFIG] Gotify.BinaryPath resolved to: %s", cfg.Gotify.BinaryPath)
	}

	log.Printf("Starting Media Viewer Server on port %d", cfg.Port)
	// Snapshot the debug flag once, lock-free, so debugLog on hot serving
	// paths doesn't acquire configMu. Mode is never mutated after startup.
	debugMode.Store(cfg.Mode == "debug")
	for section, dir := range cfg.Directories {
		if dir != "" {
			log.Printf("  %s: %s", section, dir)
		}
	}

	// Init database
	db := NewInMemoryDB()

	// Check and install missing dependencies before starting
	if !*skipDeps {
		checkAndInstallDependencies(cfg, *daemon)
	}

	// Detect ffmpeg/ffprobe for video thumbnail extraction and WebP output
	detectFFmpeg()

	// Initialize the shared notification tracker once if either notifier is
	// enabled. Both notifiers share the same on-disk set so a chapter is marked
	// notified once across services.
	var tracker *NotificationTracker
	if cfg.Gotify.Enabled || cfg.Discord.Enabled {
		dataDir := cfg.Gotify.DataDir
		if dataDir == "" {
			dataDir = "./gotify-data"
		}
		trackerPath := filepath.Join(dataDir, "notified-chapters.json")
		tracker = NewNotificationTracker(trackerPath)
	}

	// Initialize Gotify notifier if enabled. Start() spawns the gotify child
	// process and waits for its /health endpoint (up to ~30s); run it in a
	// goroutine so it does NOT block the tray icon or HTTP server from coming
	// up. Previously this was synchronous, so in tray mode (GUI-subsystem, no
	// console) the user saw nothing for up to 30s and assumed the app was hung.
	// NotifyBatch checks n.isReady() before doing anything, so notifications
	// attempted during startup are safely skipped until Start() completes. On
	// failure, n.ready stays 0 and NotifyBatch remains a no-op, so gotifyNotifier
	// is left non-nil (its IsEnabled()/status endpoints still work, and the
	// /api/gotify/toggle handler can retry Start()).
	if cfg.Gotify.Enabled {
		n := NewGotifyNotifier(cfg.Gotify, tracker)
		configMu.Lock()
		gotifyNotifier = n
		configMu.Unlock()
		// Track the in-flight Start() so Stop() (toggle-disable / shutdown) can
		// wait for it before touching n.cmd, avoiding a Start/Stop race.
		n.startDone.Add(1)
		go func() {
			defer n.startDone.Done()
			if err := n.Start(); err != nil {
				log.Printf("[GOTIFY] Failed to start: %v â€” notifications disabled", err)
				// Reset the package var to nil under the mutex so the toggle
				// retry branch (== nil) can re-Start, matching pre-async behavior.
				configMu.Lock()
				if gotifyNotifier == n {
					gotifyNotifier = nil
				}
				configMu.Unlock()
				return
			}
			// Auto-drain any notifications that were skipped during the startup
			// window (NotifyBatch short-circuits while !isReady). Without this,
			// chapters detected by a scan during startup would only be
			// recoverable via a manual "push pending" click.
			if sent := n.PushPendingNotifications(db, cfg); sent > 0 {
				log.Printf("[GOTIFY] Auto-sent %d pending notification(s) after startup", sent)
			}
		}()
	} else {
		log.Printf("[GOTIFY] Disabled in config")
	}

	if cfg.Discord.Enabled {
		dn := NewDiscordNotifier(cfg.Discord, tracker)
		configMu.Lock()
		discordNotifier = dn
		configMu.Unlock()
		log.Printf("[DISCORD] Enabled in config")
	} else {
		log.Printf("[DISCORD] Disabled in config")
	}

	// Register MIME types that Go's mime package may not know by default.
	// .webp is needed because cached thumbnails are now served as WebP files,
	// and mime.TypeByExtension(".webp") would otherwise return empty string.
	mime.AddExtensionType(".webp", "image/webp")
	// .mkv for Matroska video files
	mime.AddExtensionType(".mkv", "video/x-matroska")

	// Init thumbnail pool
	thumbnailPool = NewThumbnailPool(cfg.ThumbnailWorkers, cfg.ThumbnailDir)
	defer thumbnailPool.Stop()

	// Init metrics
	metrics = NewServerMetrics()

	// Initialize the debounced index saver
	initDebouncedSaveIndex()

	// Init rate limiter and connection limiter
	rateLimiter := NewRateLimiter(cfg.RateLimitRPS, cfg.RateLimitBurst)
	connLimiter := NewConnectionLimiter(cfg.MaxConcurrent)
	// Separate slot pool for media/thumbnail streaming routes. With ONE
	// shared pool, a cold-gallery scroll (40+ concurrent thumb requests,
	// each holding a slot through the 2s generation poll and the stream
	// itself) starved metadata traffic — gallery paging, auth, tag bar —
	// into 5s waits and 503s. Media can no longer starve metadata because
	// they draw from different pools.
	mediaConnLimiter := NewConnectionLimiter(cfg.MaxConcurrent)

	// Startup: index loading and scanning strategy based on index_on_startup config:
	//   "always"   â€” Load index first, verify in background (fast startup)
	//   "fallback" â€” Try full scan; only use index if scan fails (network drive unavailable)
	//   "never"    â€” Always do full scan, ignore index
	indexOnStartup := cfg.IndexOnStartup
	if indexOnStartup == "" {
		indexOnStartup = "always"
	}

	type scanResult struct {
		section string
		count   int
		err     error
	}

	var sectionsToFullScan []string
	indexLoadedSections := 0
	fullyScannedSections := make(map[string]bool)
	var fullyScannedMu sync.RWMutex

	switch indexOnStartup {
	case "always":
		// Load index first, then verify in background
		for section, dir := range cfg.Directories {
			if dir == "" {
				continue
			}
			loaded, err := loadIndexIntoDB(cfg, db, section)
			if loaded && err == nil {
				indexLoadedSections++
				var count int
				if section == SectionImages {
					count = len(db.GetFilesBySection(section))
				} else {
					count = len(db.GetMangaFolders(section))
				}
				log.Printf("[STARTUP] Loaded index for %s: %d items", section, count)
			} else {
				if err != nil {
					log.Printf("[STARTUP] Index load failed for %s: %v â€” will scan", section, err)
				}
				sectionsToFullScan = append(sectionsToFullScan, section)
			}
		}

	case "fallback":
		// Try full scan; fall back to index only if scan fails
		// First attempt full scan for all sections
		for section := range cfg.Directories {
			sectionsToFullScan = append(sectionsToFullScan, section)
		}

	case "never":
		// Always full scan, never use index
		for section, dir := range cfg.Directories {
			if dir != "" {
				sectionsToFullScan = append(sectionsToFullScan, section)
			}
		}
	}

	// Full-scan any sections that need it
	if len(sectionsToFullScan) > 0 {
		if indexLoadedSections == 0 || indexOnStartup == "fallback" {
			// No indices loaded (or fallback mode) â€” block until full scan completes so server has data
			log.Printf("[STARTUP] Full scanning %d sections: %v", len(sectionsToFullScan), sectionsToFullScan)
			var scanWg sync.WaitGroup
			scanResults := make(chan scanResult, len(sectionsToFullScan))

			for _, section := range sectionsToFullScan {
				dir := cfg.Directories[section]
				if dir == "" {
					continue
				}
				scanWg.Add(1)
				db.SetScanning(section, true)
				go func(sec, d string) {
					defer scanWg.Done()
					defer db.SetScanning(sec, false)
					// NOTE: do NOT ClearSection here for images â€” ScanImages
					// atomically swaps the file set via ClearAndSaveFiles at
					// the end, so clearing first would leave the section empty
					// for the entire walk. Manga branches clear below because
					// SaveMangaFolders needs the old folder list gone first.
					start := time.Now()
					switch sec {
					case SectionImages:
						ctx, cancel := context.WithTimeout(context.Background(), scanTimeoutDuration())
						defer cancel()
						if err := ScanImages(ctx, d, db, sec); err != nil {
							log.Printf("[STARTUP ERROR] Failed to scan %s: %v", sec, err)
							scanResults <- scanResult{sec, 0, err}
						} else {
							files := db.GetFilesBySection(sec)
							metrics.FilesScanned.Add(uint64(len(files)))
							log.Printf("[STARTUP] Scanned %s: %d files (%v)", sec, len(files), time.Since(start))
							scanResults <- scanResult{sec, len(files), nil}
						}
					case SectionManga:
						db.ClearSection(sec)
						folders := ScanMangaStructure(d)
						db.SaveMangaFolders(sec, folders)
						log.Printf("[STARTUP] Scanned %s: %d folders (%v)", sec, len(folders), time.Since(start))
						scanResults <- scanResult{sec, len(folders), nil}
					case SectionHManga:
						db.ClearSection(sec)
						folders := ScanHMangaStructure(d)
						db.SaveMangaFolders(sec, folders)
						log.Printf("[STARTUP] Scanned %s: %d folders (%v)", sec, len(folders), time.Since(start))
						scanResults <- scanResult{sec, len(folders), nil}
					}
				}(section, dir)
			}

			scanWg.Wait()
			close(scanResults)
			totalCount := 0
			for result := range scanResults {
				fullyScannedMu.Lock()
				fullyScannedSections[result.section] = true
				fullyScannedMu.Unlock()
				if result.err != nil {
					// Scan failed â€” try loading from index as fallback
					if indexOnStartup == "fallback" {
						log.Printf("[STARTUP] Scan failed for %s, trying index fallback: %v", result.section, result.err)
						dir := cfg.Directories[result.section]
						if dir != "" {
							loaded, loadErr := loadIndexIntoDB(cfg, db, result.section)
							if loaded && loadErr == nil {
								indexLoadedSections++
								log.Printf("[STARTUP] Fallback: loaded index for %s", result.section)
							} else if loadErr != nil {
								log.Printf("[STARTUP] Fallback: index load also failed for %s: %v", result.section, loadErr)
							}
						}
					}
				} else {
					totalCount += result.count
				}
				if err := saveSectionIndex(cfg, db, result.section); err != nil {
					log.Printf("[STARTUP] Failed to save index for %s: %v", result.section, err)
				}
			}
			log.Printf("[STARTUP] Full scan complete â€” %d total items", totalCount)
		} else {
			// Some indices loaded â€” scan remaining sections in background, start serving immediately
			log.Printf("[STARTUP] Background scanning %d sections that had no index: %v", len(sectionsToFullScan), sectionsToFullScan)
			for _, section := range sectionsToFullScan {
				dir := cfg.Directories[section]
				if dir == "" {
					continue
				}
				go func(sec, d string) {
					db.SetScanning(sec, true)
					defer db.SetScanning(sec, false)
					// NOTE: do NOT ClearSection here for images â€” ScanImages
					// atomically swaps the file set via ClearAndSaveFiles at
					// the end, so clearing first would leave the section empty
					// for the entire walk. Manga branches clear below.
					start := time.Now()
					switch sec {
					case SectionImages:
						ctx, cancel := context.WithTimeout(context.Background(), scanTimeoutDuration())
						defer cancel()
						if err := ScanImages(ctx, d, db, sec); err != nil {
							log.Printf("[STARTUP ERROR] Failed to scan %s: %v", sec, err)
							return
						}
						files := db.GetFilesBySection(sec)
						metrics.FilesScanned.Add(uint64(len(files)))
						log.Printf("[STARTUP] Background scan completed %s: %d files (%v)", sec, len(files), time.Since(start))
					case SectionManga:
						db.ClearSection(sec)
						folders := ScanMangaStructure(d)
						db.SaveMangaFolders(sec, folders)
						log.Printf("[STARTUP] Background scan completed %s: %d folders (%v)", sec, len(folders), time.Since(start))
					case SectionHManga:
						db.ClearSection(sec)
						folders := ScanHMangaStructure(d)
						db.SaveMangaFolders(sec, folders)
						log.Printf("[STARTUP] Background scan completed %s: %d folders (%v)", sec, len(folders), time.Since(start))
					}
					fullyScannedMu.Lock()
					fullyScannedSections[sec] = true
					fullyScannedMu.Unlock()
					if err := saveSectionIndex(cfg, db, sec); err != nil {
						log.Printf("[STARTUP] Failed to save index for %s: %v", sec, err)
					}
				}(section, dir)
			}
		}
	}

	// Start background verification for index-loaded sections (skip freshly full-scanned sections)
	if indexLoadedSections > 0 && indexOnStartup != "never" {
		go func() {
			time.Sleep(2 * time.Second)
			for section, dir := range cfg.Directories {
				if dir == "" {
					continue
				}
				if db.IsScanning(section) {
					continue
				}
				fullyScannedMu.RLock()
				skip := fullyScannedSections[section]
				fullyScannedMu.RUnlock()
				if skip {
					log.Printf("[VERIFY] Skipping %s â€” freshly full-scanned", section)
					continue
				}
				verifySection(cfg, db, section)
			}
		}()
	}

	// Start periodic directory rescan if enabled
	startPeriodicRescan(cfg, db, 10*time.Second)

	// Set Gin mode
	if cfg.Mode == "debug" {
		gin.SetMode(gin.DebugMode)
		log.Println("[STARTUP] Running in DEBUG mode")
	} else {
		gin.SetMode(gin.ReleaseMode)
		log.Println("[STARTUP] Running in RELEASE mode")
	}

	// Setup router with security middleware
	var r *gin.Engine
	if cfg.Mode == "debug" {
		// gin.Default() = gin.New() + gin.Logger() (writes to os.Stdout) +
		// gin.Recovery(). In tray mode os.Stdout is the raw log file, so
		// gin.Logger's per-request lines would bypass the buffered writer and
		// incur a syscall each. Route gin's logger through the thread-safe
		// buffered writer (trayLogWriter) when in tray mode so request logs
		// are coalesced with the rest of the log output.
		r = gin.New()
		if trayLogWriter != nil {
			r.Use(gin.LoggerWithWriter(trayLogWriter))
		} else {
			r.Use(gin.Logger())
		}
		r.Use(gin.Recovery())
	} else {
		r = gin.New()
		r.Use(gin.Recovery())
	}

	// Set trusted proxies to prevent IP spoofing via X-Forwarded-For headers
	r.SetTrustedProxies(cfg.TrustedProxies)

	// Apply global middleware â€” security headers, CORS, rate limiting, metrics.
	// Connection limiting is applied ONLY to the API group (not static files/media)
	// so that long-lived media streaming connections don't exhaust the semaphore
	// and block new clients from connecting.
	// MinWriteRateMiddleware evicts stalled or trickle connections on ALL
	// routes: connections that stop writing entirely (after the grace period)
	// or crawl below MinWriteRateBytes/sec (default 50 KB/s) are terminated to
	// free server resources. Progressing streams are never killed.
	r.Use(SecurityHeadersMiddleware())
	r.Use(SetupCORS(cfg))
	r.Use(MaxBodySize(int64(cfg.MaxRequestMB) * 1024 * 1024))
	r.Use(RateLimitMiddleware(rateLimiter))
	r.Use(MetricsMiddleware(metrics))
	r.Use(MinWriteRateMiddleware(cfg.MinWriteRateBytes, time.Duration(cfg.WriteTimeoutSec)*time.Second))

	// Explicit route for /index.html
	r.GET("/index.html", func(c *gin.Context) {
		execPath, err := os.Executable()
		if err != nil {
			c.JSON(500, gin.H{"error": "Internal server error"})
			return
		}
		execDir := filepath.Dir(execPath)
		c.File(filepath.Join(execDir, "web", "index.html"))
	})

	// API Routes — connection-limited. Metadata endpoints share connLimiter;
	// the four streaming routes below register on mediaAPI with their own
	// mediaConnLimiter pool so bulk media fetches can't starve them.
	api := r.Group("/api")
	{
		api.Use(ConnectionLimitMiddleware(connLimiter, time.Duration(cfg.ConnLimitAcquireTimeoutSec)*time.Second))
		api.Use(ValidateSection(cfg))

		// ---- Authentication (Phase 1) ----
		// When auth is disabled everything stays public and /api/admin/* is
		// disabled. When enabled: manga media/files stay public, everything
		// else requires a signed-in user.
		authCtx := setupAuthRoutes(api, cfg)
		if authCtx.enabled {
			startAdminAPI(cfg, authCtx.store)
		}

		// Streaming sibling group: same /api prefix and same auth gates, but
		// a dedicated connection-limit pool. /thumbnail/*path and
		// /media/*path hold their slot for the whole (2s poll + response
		// stream) lifetime; isolating them keeps gallery/auth/tag requests
		// serveable no matter how many originals are transferring.
		mediaAPI := r.Group("/api")
		mediaAPI.Use(ConnectionLimitMiddleware(mediaConnLimiter, time.Duration(cfg.ConnLimitAcquireTimeoutSec)*time.Second))
		mediaAPI.Use(ValidateSection(cfg))

		// Series info endpoint
		api.GET("/series-info", authCtx.readGate(), func(c *gin.Context) {
			section := c.Query("section")
			seriesName := c.Query("series")

			if section == "" || seriesName == "" {
				c.JSON(400, gin.H{"error": "section and series parameters are required"})
				return
			}

			dir := cfg.Directories[section]
			if dir == "" {
				c.JSON(400, gin.H{"error": "Directory not configured for section: " + section})
				return
			}

			sanitizedSeries, err := SanitizePath(seriesName)
			if err != nil {
				c.JSON(403, gin.H{"error": "Invalid series name"})
				return
			}

			seriesDir := filepath.Join(dir, sanitizedSeries)
			stat, err := os.Stat(seriesDir)
			if err != nil || !stat.IsDir() {
				c.JSON(404, gin.H{"error": "Series not found"})
				return
			}

			info := readSeriesInfo(seriesDir, sanitizedSeries)
			if info.CoverPath != "" && !strings.HasPrefix(info.CoverPath, "http") {
				info.CoverPath = sanitizedSeries + "/" + info.CoverPath
			}

			c.JSON(200, info)
		})

		// Config (L6): intentionally the one ungated API route — the PWA and
		// the login page must know whether auth is on and which sections
		// exist before anyone signs in. Only booleans are exposed (never the
		// real directory paths), and everything here is also inferable from
		// 401/404 responses, so the exposure is bootstrap metadata, not
		// secrets. Marked no-store so a shared cache never keeps a stale
		// authEnabled=false after auth is turned on.
		api.GET("/config", func(c *gin.Context) {
			c.Header("Cache-Control", "no-store")
			// Restricted to the three known sections so a stray key added to
			// Directories later can never leak through this public route.
			dirs := map[string]bool{}
			for _, section := range []string{SectionImages, SectionManga, SectionHManga} {
				dirs[section] = cfg.Directories[section] != ""
			}
			c.JSON(200, gin.H{
				"serverMode":  true,
				"directories": dirs,
				"authEnabled": cfg.Auth.Enabled,
			})
		})

		// Health check endpoint
		api.GET("/health", func(c *gin.Context) {
			health := gin.H{
				"status":    "healthy",
				"timestamp": time.Now().Unix(),
				"uptime":    time.Since(startTime).String(),
				"metrics":   metrics.GetStats(),
			}

			// Check critical resources
			var checks []string
			if thumbnailPool.QueueLen() > 900 {
				checks = append(checks, "thumbnail_queue_near_capacity")
			}
			if metrics.RequestsActive.Load() > int32(cfg.MaxConcurrent-5) {
				checks = append(checks, "high_concurrent_load")
			}

			if len(checks) > 0 {
				health["status"] = "degraded"
				health["checks"] = checks
				c.JSON(503, health)
				return
			}

			c.JSON(200, health)
		})

		// Metrics endpoint
		api.GET("/metrics", authCtx.adminGate(), func(c *gin.Context) {
			c.JSON(200, metrics.GetStats())
		})

		// Recent server log lines for the tag-management Console view.
		// Query params: after=<seq> to fetch only newer lines (poll cursor,
		// 0 = everything), limit=<n> to cap the response (default 500).
		api.GET("/logs", authCtx.adminGate(), func(c *gin.Context) {
			after, _ := strconv.Atoi(c.DefaultQuery("after", "0"))
			limit, _ := strconv.Atoi(c.DefaultQuery("limit", "500"))
			if limit < 1 || limit > logRingCapacity {
				limit = logRingCapacity
			}
			lines, newest := logRingSnapshot(after, limit)
			c.JSON(200, gin.H{"lines": lines, "cursor": newest})
		})

		// Scan - synchronous, returns results
		api.POST("/scan/:section", authCtx.adminGate(), func(c *gin.Context) {
			section := c.Param("section")
			log.Printf("[API] /api/scan/%s called from %s", section, c.ClientIP())
			dir := cfg.Directories[section]
			if dir == "" {
				c.JSON(400, gin.H{"error": "Directory not configured for section: " + section})
				return
			}

			if !db.TrySetScanning(section) {
				c.JSON(400, gin.H{"error": "Scan already in progress"})
				return
			}

			log.Printf("[SCAN] Starting scan for %s at %s", section, dir)
			start := time.Now()

			// Capture previous manga state for notifications.
			// Snapshot the notifier under configMu â€” a concurrent toggle can
			// nil the package var mid-scan, which would dereference nil below.
			isMangaSection := section == SectionManga || section == SectionHManga
			gn := getGotifyNotifier()
			dn := getDiscordNotifier()
			notifiersActive := gn != nil || dn != nil
			var prevMangaState map[string][]string
			var prevArchiveState map[string][]string
			if notifiersActive && isMangaSection {
				if section == SectionHManga {
					// h-manga notifies on archive additions, not new chapter
					// subdirectories. Snapshot the disk-derived archive set so
					// the post-scan diff can detect new archive files.
					prevArchiveState = getHMangaArchiveSnapshot(dir)
				} else {
					prevMangaState = getMangaChapterSnapshot(db, section)
				}
			}

			// We do NOT clear the section here for ANY section. Images use
			// ClearAndSaveFiles (atomic swap at end of walk); manga/h-manga
			// use SaveMangaFolders, which likewise replaces the section
			// under the DB write lock. Clearing first left the section
			// empty for the entire (minutes-long on a network drive) scan -
			// readers served an empty list, AND the empty window made the
			// periodic orphan cull treat every manga/h-manga thumbnail as
			// deleted, wiping the thumbnail cache and forcing rebuilds.

			var files []MediaFile
			var folders []Series
			var scanErr error

			switch section {
			case SectionImages:
				func() {
					// API scan uses longer timeout since it can take time for large directories
					ctx, cancel := context.WithTimeout(context.Background(), scanTimeoutDuration())
					defer cancel()
					scanErr = ScanImages(ctx, dir, db, section)
					if scanErr != nil {
						log.Printf("[SCAN ERROR] %v", scanErr)
						return
					}
					files = db.GetFilesBySection(section)
					metrics.FilesScanned.Add(uint64(len(files)))
					log.Printf("[SCAN] Found %d files in %s", len(files), section)
				}()
			case SectionManga:
				folders = ScanMangaStructure(dir)
				db.SaveMangaFolders(section, folders)
				log.Printf("[SCAN] Found %d folders in %s", len(folders), section)
			case SectionHManga:
				folders = ScanHMangaStructure(dir)
				db.SaveMangaFolders(section, folders)
				log.Printf("[SCAN] Found %d folders in %s", len(folders), section)
			}

			db.SetScanning(section, false)
			log.Printf("[SCAN] Completed %s in %v", section, time.Since(start))

			// Send notifications for new manga chapters in the BACKGROUND.
			// Use the snapshot taken before the scan; if a toggle disabled a
			// notifier mid-scan, its NotifyBatch no-ops via isReady()/Enabled.
			// Same rationale as rescanSection: a dead notifier's per-series
			// timeouts must not pin this handler (limiter slot + client) —
			// or the periodic verify that waits on the scanning flag — for
			// the whole push backlog.
			//
			// Only save the index if the scan succeeded
			if scanErr == nil {
				if err := saveSectionIndex(cfg, db, section); err != nil {
					log.Printf("[SCAN] Failed to save index for %s: %v", section, err)
				}
			}

			if notifiersActive && isMangaSection && scanErr == nil {
				go func() {
					if section == SectionHManga && prevArchiveState != nil {
						currentArchiveState := getHMangaArchiveSnapshot(dir)
						newArchives := diffHMangaArchives(prevArchiveState, currentArchiveState)
						notifyNewArchives(newArchives, section, gn, dn)
					} else {
						currentFolders := db.GetMangaFolders(section)
						newChapters := diffMangaChapters(prevMangaState, currentFolders, section)
						if len(newChapters) > 0 {
							grouped := make(map[string][]string)
							for _, nc := range newChapters {
								grouped[nc.Series] = append(grouped[nc.Series], nc.Chapter)
							}
							for series, chapters := range grouped {
								if gn != nil {
									gn.NotifyBatch(series, section, chapters)
								}
								if dn != nil {
									dn.NotifyBatch(series, section, chapters)
								}
							}
						}
					}
				}()
			}

			if scanErr != nil {
				c.JSON(500, gin.H{"error": "Scan failed: " + scanErr.Error()})
				return
			}

			if section == SectionImages {
				tags := db.GetAllTags()
				log.Printf("[SCAN] Returning %d files with %d tags", len(files), len(tags))
				c.JSON(200, gin.H{
					"files": files,
					"tags":  tags,
					"count": len(files),
				})
			} else {
				c.JSON(200, gin.H{
					"folders": folders,
					"count":   len(folders),
				})
			}
		})

		// Scan status
		api.GET("/scan/status", authCtx.userGate(), func(c *gin.Context) {
			status := make(map[string]bool)
			for _, section := range []string{SectionImages, SectionManga, SectionHManga} {
				status[section] = db.IsScanning(section)
			}
			c.JSON(200, gin.H{"scanning": status})
		})

		// Reindex - incremental, uses verifySection (checks mtime, adds new,
		// removes deleted). Runs ASYNCHRONOUSLY in a goroutine and returns
		// immediately with 202 Accepted so the client can disconnect while
		// the index walks the directory. The outcome is cached on the DB
		// and exposed via /api/reindex/status?section=X so the client can
		// pick up the result when it next navigates to the section.
		api.POST("/reindex/:section", authCtx.adminGate(), func(c *gin.Context) {
			section := c.Param("section")
			log.Printf("[API] /api/reindex/%s called from %s", section, c.ClientIP())
			// cfg.Directories is keyed by the canonical section names
			// (images/manga/h-manga), so a missing entry rejects both
			// unknown sections and unconfigured ones in one check.
			dir := cfg.Directories[section]
			if dir == "" {
				c.JSON(400, gin.H{"error": "Unknown or unconfigured section: " + section})
				return
			}

			if !db.TrySetScanning(section) {
				c.JSON(409, gin.H{"error": "Scan already in progress"})
				return
			}

			log.Printf("[REINDEX] Queueing async incremental reindex for %s", section)

			// Detach the work from the HTTP handler. The goroutine owns the
			// scanning lock for its entire lifetime; the DB's lastReindex
			// entry survives the connection so a later client can observe
			// the outcome.
			go func(section, dir string) {
				start := time.Now()
				changed := false
				errMsg := ""

				// Panic-recover so a crash in the worker can't wedge the
				// scanning lock in true state forever (which would block
				// every future /scan and /reindex for this section).
				defer func() {
					if r := recover(); r != nil {
						errMsg = fmt.Sprintf("panic: %v", r)
						log.Printf("[REINDEX] PANIC in %s: %v", section, r)
					}
					count := 0
					if section == SectionImages {
						count = len(db.GetFilesBySection(section))
					} else {
						count = len(db.GetMangaFolders(section))
					}
					// Write the final result BEFORE releasing the scanning
					// lock. A polling client that observes running=false is
					// guaranteed to also see the completed result â€” no
					// window where it sees "not running, but still the old
					// (or partial) result" and mis-reports "no changes".
					db.SetLastReindex(section, reindexResult{
						StartedAt:   start,
						CompletedAt: time.Now(),
						Changed:     changed,
						Count:       count,
						Error:       errMsg,
					})
					db.SetScanning(section, false)
					log.Printf("[REINDEX] Completed %s in %v (changed=%v, err=%q)",
						section, time.Since(start), changed, errMsg)
				}()

				switch section {
				case SectionImages:
					changed = verifyImagesSection(cfg, db, section, dir)
				case SectionManga:
					changed = verifyMangaSection(cfg, db, section, dir)
				case SectionHManga:
					changed = verifyMangaSection(cfg, db, section, dir)
				}

				if changed {
					if err := saveSectionIndex(cfg, db, section); err != nil {
						log.Printf("[REINDEX] Failed to save index for %s: %v", section, err)
						errMsg = err.Error()
					}
				} else {
					log.Printf("[REINDEX] No changes for %s â€” skipping index save", section)
				}
			}(section, dir)

			// 202 Accepted â€” work is in flight, client may disconnect.
			// Polling endpoint: GET /api/reindex/status?section=X
			c.JSON(202, gin.H{
				"section":  section,
				"status":   "started",
				"started":  time.Now(),
				"poll_url": fmt.Sprintf("/api/reindex/status?section=%s", section),
			})
		})

		// Reindex status - reports the most recent reindex result for a
		// section so a client that disconnected during the original POST
		// (or a different client on a later visit) can still observe the
		// outcome. Returns the cached reindexResult plus a `running` flag
		// derived from the scanning lock. If no reindex has ever been
		// requested for the section, `running` and `has_result` are both
		// false and the client can safely fall back to a plain fetch.
		api.GET("/reindex/status", authCtx.userGate(), func(c *gin.Context) {
			section := c.DefaultQuery("section", "")
			if section == "" {
				c.JSON(400, gin.H{"error": "section query parameter is required"})
				return
			}
			result, ok := db.GetLastReindex(section)
			// Use a pointer so the field serializes as `null` when no
			// reindex has finished for this section â€” otherwise the
			// zero-value struct (with 0001-01-01 timestamps) leaks
			// into the response.
			var resultPtr *reindexResult
			if ok {
				resultPtr = &result
			}
			c.JSON(200, gin.H{
				"section":    section,
				"running":    db.IsScanning(section),
				"has_result": ok,
				"result":     resultPtr,
			})
		})

		// Files
		api.GET("/files", authCtx.readGate(), func(c *gin.Context) {
			section := c.DefaultQuery("section", SectionImages)
			log.Printf("[API] /api/files?section=%s called from %s", section, c.ClientIP())
			c.JSON(200, db.GetFilesBySection(section))
		})

		// Paginated file listing for the gallery - returns ONE page of the
		// current visible view (tag / search / favorites / sort applied
		// server-side). This exists because /api/files returns the ENTIRE
		// library per section (multi-MB JSON with every file's tag list)
		// just to paint 50 cards on screen. Responses are ETag-validated
		// against the DB mutation counter, so revalidating an unchanged
		// page costs a 304.
		// GET /api/gallery/files?section=images&limit=50&offset=0&tag=...&q=...&sort=mtime_desc&favorite=<path>...
		api.GET("/gallery/files", authCtx.readGate(), func(c *gin.Context) {
			section := c.DefaultQuery("section", SectionImages)
			if section != SectionImages {
				c.JSON(400, gin.H{"error": "paginated file listing only supported for images"})
				return
			}
			limit := 50
			if l, err := strconv.Atoi(c.DefaultQuery("limit", "50")); err == nil {
				limit = l
			}
			if limit < 1 {
				limit = 1
			}
			if limit > 500 {
				limit = 500
			}
			offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))
			if offset < 0 {
				offset = 0
			}
			tag := c.Query("tag")
			search := c.Query("q")
			sortMode := c.DefaultQuery("sort", "mtime_desc")
			favList := c.QueryArray("favorite")
			var favSet map[string]bool
			if len(favList) > 0 {
				favSet = make(map[string]bool, len(favList))
				for _, p := range favList {
					favSet[p] = true
				}
			}

			rev := db.rev.Load()
			h := fnv.New64a()
			// _,_ - fnv writer never returns an error
			_, _ = fmt.Fprintf(h, "%s|%s|%s|%s|%d|%d|", section, tag, search, sortMode, limit, offset)
			// favList contents affect the result set, so they must be part
			// of the ETag too - otherwise toggling favorites off could serve
			// a stale ETag-matching favorites-filtered page.
			for _, p := range favList {
				h.Write([]byte(p))
			}
			etag := fmt.Sprintf("\"g%d-%x\"", rev, h.Sum64())
			c.Header("Cache-Control", "private, no-cache")
			c.Header("ETag", etag)
			if inm := c.GetHeader("If-None-Match"); inm != "" {
				norm := func(s string) string {
					s = strings.TrimSpace(s)
					s = strings.TrimPrefix(s, "W/")
					return strings.Trim(s, "\"")
				}
				for _, cand := range strings.Split(inm, ",") {
					if norm(cand) == norm(etag) {
						c.Status(http.StatusNotModified)
						return
					}
				}
			}

			files := db.QueryFiles(section, tag, search, favSet, sortMode)
			total := len(files)
			start := offset
			if start > total {
				start = total
			}
			end := start + limit
			if end > total {
				end = total
			}
			page := files[start:end]
			if page == nil {
				page = []MediaFile{}
			}
			c.JSON(200, gin.H{"files": page, "total": total, "offset": offset, "limit": limit})
		})

		// Folders (for manga/h-manga)
		api.GET("/folders", authCtx.readGate(), func(c *gin.Context) {
			section := c.DefaultQuery("section", "manga")
			log.Printf("[API] /api/folders?section=%s called from %s", section, c.ClientIP())
			folders := db.GetMangaFolders(section)
			// Manga series cards use the splash cover as their thumbnail;
			// enrich with a section-root-relative coverPath (http URLs stay
			// empty so the frontend falls back to the first chapter image).
			if section == SectionManga {
				if dir := cfg.Directories[section]; dir != "" {
					enriched := make([]Series, len(folders))
					copy(enriched, folders)
					for i := range enriched {
						info := readSeriesInfo(filepath.Join(dir, enriched[i].Name), enriched[i].Name)
						if info.CoverPath != "" && !strings.HasPrefix(info.CoverPath, "http") {
							enriched[i].CoverPath = enriched[i].Name + "/" + info.CoverPath
						}
					}
					folders = enriched
				}
			}
			c.JSON(200, folders)
		})

		// Tags
		api.GET("/tags", authCtx.userGate(), func(c *gin.Context) {
			c.JSON(200, db.GetAllTags())
		})

		// Tags with counts (returns map of tag -> count)
		// Accepts optional section query param to filter by section
		// Optional limit truncates to the top N tags (stats are already
		// sorted by count desc) so the sidebar's popular-tags panel doesn't
		// have to download every tag in the library.
		api.GET("/tags/stats", authCtx.readGate(), func(c *gin.Context) {
			section := c.DefaultQuery("section", "")
			stats := db.GetTagStats(section)
			if l, err := strconv.Atoi(c.Query("limit")); err == nil && l > 0 && l < len(stats) {
				stats = stats[:l]
			}
			c.JSON(200, stats)
		})

		// Files by tag (optionally filtered by section)
		api.GET("/tags/:tag/files", authCtx.readGate(), func(c *gin.Context) {
			tag := c.Param("tag")
			section := c.DefaultQuery("section", "")
			c.JSON(200, db.GetFilesByTag(tag, section))
		})

		// Fuzzy global search across series/books/files.
		api.GET("/search", authCtx.readGate(), func(c *gin.Context) {
			q := strings.TrimSpace(c.Query("q"))
			if q == "" {
				c.JSON(200, gin.H{"results": []SearchHit{}})
				return
			}
			limit, _ := strconv.Atoi(c.DefaultQuery("limit", "20"))
			c.JSON(200, gin.H{"results": db.Search(q, c.Query("section"), limit)})
		})

		// Tag autocomplete for the modal tag editor.
		api.GET("/tags/suggest", authCtx.userGate(), func(c *gin.Context) {
			q := strings.TrimSpace(c.Query("q"))
			limit, _ := strconv.Atoi(c.DefaultQuery("limit", "15"))
			if q == "" {
				c.JSON(200, gin.H{"suggestions": []TagStat{}})
				return
			}
			c.JSON(200, gin.H{"suggestions": db.SuggestTags(q, limit)})
		})

		// Search-bar tag completion (paheal-style): prefix match, count-desc,
		// section-scoped so anonymous users on the public manga section get
		// suggestions without hitting the auth gate.
		api.GET("/tags/autocomplete", authCtx.readGate(), func(c *gin.Context) {
			q := strings.TrimSpace(c.Query("q"))
			section := c.Query("section")
			limit, _ := strconv.Atoi(c.DefaultQuery("limit", "100"))
			c.JSON(200, gin.H{"suggestions": db.AutocompleteTags(q, section, limit)})
		})

		// Update tags for a specific file. Catch-all so nested paths
		// ("subdir/img.jpg") address correctly â€” the previous single-segment
		// ":path" route 404'd on any file not in the section root. Static
		// sibling routes (/tags/bulk, /tags/flush) cannot coexist with this
		// catch-all in gin's route tree, so they are dispatched manually.
		api.POST("/tags/*path", authCtx.adminGate(), func(c *gin.Context) {
			sub := strings.TrimPrefix(c.Param("path"), "/")
			switch sub {
			case "bulk":
				handleBulkTagUpdate(c, cfg, db)
			case "flush":
				handleTagFlush(c, cfg, db)
			default:
				relPath := sub
				var req struct {
					Tags []string `json:"tags"`
				}
				if err := c.ShouldBindJSON(&req); err != nil {
					c.JSON(400, gin.H{"error": "Invalid request"})
					return
				}
				if err := db.UpdateFileTags(relPath, req.Tags); err != nil {
					c.JSON(500, gin.H{"error": err.Error()})
					return
				}
				section := db.GetFileSection(relPath)
				if section != "" {
					debouncedSaveIndex(cfg, db, section)
				}
				c.JSON(200, gin.H{"success": true})
			}
		})

		// Rescan specific directory
		api.POST("/scan/:section/:folder", authCtx.adminGate(), func(c *gin.Context) {
			section := c.Param("section")
			folder := c.Param("folder")
			quick := c.DefaultQuery("mode", "full") == "quick"

			log.Printf("[API] Rescan request: section=%s, folder=%s, quick=%v", section, folder, quick)

			// Start async scan
			go func() {
				if err := db.ScanDirectory(section, folder, quick); err != nil {
					log.Printf("[SCAN ERROR] %v", err)
				}
			}()

			c.JSON(202, gin.H{
				"message":   "Scan started",
				"section":   section,
				"folder":    folder,
				"quickMode": quick,
			})
		})

		// Thumbnail status. The underlying audit (3 stats per indexed file +
		// a full cache-tree walk + the all-sections keep set) used to run
		// synchronously inside every request while holding a limiter slot —
		// a polling admin page could burn tens of seconds of server time
		// repeatedly, on the same disk users are streaming from. Now: the
		// FIRST poll per section still audits inline (the UI needs a full
		// result immediately, response shape unchanged), every later poll
		// serves the cached audit and refreshes in the background, at most
		// once per section per TTL, never concurrently for the same section.
		api.GET("/thumbnails/status", authCtx.userGate(), func(c *gin.Context) {
			section := c.DefaultQuery("section", SectionImages)
			c.Header("Cache-Control", "no-store")

			thumbStatusMu.Lock()
			entry, have := thumbStatusCache[section]
			refreshing := thumbStatusBusy[section]
			stale := !have || time.Since(entry.at) > thumbStatusTTL
			shouldRefresh := stale && !refreshing
			if shouldRefresh {
				thumbStatusBusy[section] = true
			}
			thumbStatusMu.Unlock()

			if !have {
				result := computeThumbStatus(section, db)
				thumbStatusMu.Lock()
				thumbStatusCache[section] = thumbStatusEntry{result: result, at: time.Now()}
				thumbStatusBusy[section] = false
				thumbStatusMu.Unlock()
				c.JSON(200, result)
				return
			}

			if shouldRefresh {
				go func() {
					result := computeThumbStatus(section, db)
					thumbStatusMu.Lock()
					thumbStatusCache[section] = thumbStatusEntry{result: result, at: time.Now()}
					thumbStatusBusy[section] = false
					thumbStatusMu.Unlock()
				}()
			}

			c.JSON(200, entry.result)
		})

		// Generate missing thumbnails
		api.POST("/thumbnails/generate", authCtx.adminGate(), func(c *gin.Context) {
			section := c.DefaultQuery("section", SectionImages)
			limit := 0
			if l := c.Query("limit"); l != "" {
				if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
					limit = parsed
				}
			}

			audit, _ := thumbnailPool.AuditSection(section, db)
			missingFiles := audit.MissingFiles
			if limit > 0 && limit < len(missingFiles) {
				missingFiles = missingFiles[:limit]
			}

			go func() {
				prewarmThumbnails(thumbnailPool, section, missingFiles)
			}()

			c.JSON(202, gin.H{
				"message":      "Thumbnail generation started",
				"count":        len(missingFiles),
				"section":      section,
				"limit":        limit,
				"totalMissing": audit.Missing,
			})
		})

		// Generate thumbnail for specific file
		api.POST("/thumbnails/generate/*path", authCtx.adminGate(), func(c *gin.Context) {
			relPath := strings.TrimPrefix(c.Param("path"), "/")
			section := c.DefaultQuery("section", SectionImages)
			// M4: reject an unconfigured section up front rather than relying on
			// the worker's "section not configured" error.
			if _, ok := configuredSectionDir(cfg, section); !ok {
				c.JSON(400, gin.H{"error": "Section not configured: " + section})
				return
			}

			sanitizedPath, err := SanitizePath(relPath)
			if err != nil {
				c.JSON(400, gin.H{"error": "Invalid path"})
				return
			}

			if err := ValidateFileType(sanitizedPath); err != nil {
				c.JSON(400, gin.H{"error": "Invalid file type"})
				return
			}

			// Generate synchronously with timeout
			resultChan := make(chan error, 1)
			go func() {
				resultChan <- GenerateThumbnail(sanitizedPath, section)
			}()

			select {
			case err := <-resultChan:
				if err != nil {
					c.JSON(500, gin.H{"error": err.Error()})
					return
				}
				c.JSON(200, gin.H{"success": true})
			case <-time.After(30 * time.Second):
				c.JSON(504, gin.H{"error": "Thumbnail generation timeout"})
			}
		})

		api.POST("/thumbnails/cull-orphans", authCtx.adminGate(), func(c *gin.Context) {
			section := c.DefaultQuery("section", SectionImages)
			// Refuse to cull against an empty keep-set (all sections empty /
			// mid-scan): "we don't know what's live" is not "nothing is
			// live", and the latter would delete the entire thumbnail cache.
			keepSet := buildAllSectionsKeepSet(db)
			if len(keepSet) == 0 {
				c.JSON(409, gin.H{"error": "No files indexed - refusing to cull (would delete the entire thumbnail cache)"})
				return
			}
			orphans := thumbnailPool.FindOrphans(section, db, keepSet)
			if len(orphans) == 0 {
				c.JSON(200, gin.H{"deleted": 0, "message": "No orphaned thumbnails"})
				return
			}
			if !orphanCullMu.TryLock() {
				c.JSON(409, gin.H{"error": "An orphan cull is already running"})
				return
			}
			// Deleting >100k files can take far longer than a browser fetch
			// timeout (this is why the button looked like it did nothing).
			// Run the cull in the background; the client polls
			// /thumbnails/status for the shrinking orphan count.
			log.Printf("[CULL] Starting orphan cull: %d file(s)", len(orphans))
			go func() {
				defer orphanCullMu.Unlock()
				deleted, err := thumbnailPool.CullOrphans(orphans)
				if err != nil {
					log.Printf("[CULL] Completed with errors: %d deleted, first error: %v", deleted, err)
					return
				}
				log.Printf("[CULL] Completed: %d orphaned thumbnail(s) deleted", deleted)
			}()
			c.JSON(202, gin.H{"status": "started", "total_orphans": len(orphans)})
		})

		api.GET("/thumbnails/orphans", authCtx.userGate(), func(c *gin.Context) {
			section := c.DefaultQuery("section", SectionImages)
			orphans := thumbnailPool.FindOrphans(section, db, buildAllSectionsKeepSet(db))
			list := orphans
			if len(list) > 500 {
				list = list[:500]
			}
			c.JSON(200, gin.H{"section": section, "orphans": list, "count": len(orphans), "truncated": len(orphans) > 500})
		})

		api.GET("/gotify/status", authCtx.userGate(), func(c *gin.Context) {
			configMu.Lock()
			gcfg := currentConfig.Gotify
			// "running" reflects actual readiness (Start() completed), not just
			// enabled+present â€” during background startup the notifier exists
			// but isn't ready to send notifications yet.
			running := gotifyNotifier != nil && gotifyNotifier.isReady()
			gn := gotifyNotifier
			configMu.Unlock()

			pendingCount := 0
			if gn != nil {
				pendingCount = len(gn.GetPendingNotifications(db))
			}

			c.JSON(200, gin.H{
				"enabled":          gcfg.Enabled,
				"running":          running,
				"port":             gcfg.Port,
				"default_priority": gcfg.DefaultPriority,
				"cooldown_sec":     gcfg.CooldownSec,
				"pending_count":    pendingCount,
			})
		})

		api.POST("/gotify/toggle", authCtx.adminGate(), func(c *gin.Context) {
			var req struct {
				Enabled bool `json:"enabled"`
			}
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(400, gin.H{"error": "Invalid request"})
				return
			}

			// M10: configMu only guards the pointer/config swap. Start() can
			// block up to ~30s on the gotify health check and Stop() up to a
			// few seconds; performing either while holding configMu stalls EVERY
			// getCurrentConfig() reader — i.e. all API endpoints — for that
			// window. This request may legitimately block (it is a synchronous
			// toggle), but it must not take the whole server down with it.
			configMu.Lock()
			var stale *GotifyNotifier
			startNeeded := false
			stoppedExisting := false
			gCfg := currentConfig.Gotify
			switch {
			case req.Enabled && gotifyNotifier != nil && !gotifyNotifier.isReady():
				// Present but not ready (e.g. a failed background Start()):
				// stop the stale notifier, then create + start a fresh one.
				stale = gotifyNotifier
				gotifyNotifier = nil
				startNeeded = true
			case req.Enabled && gotifyNotifier == nil:
				startNeeded = true
			case !req.Enabled && gotifyNotifier != nil:
				stale = gotifyNotifier
				gotifyNotifier = nil
				currentConfig.Gotify.Enabled = false
				stoppedExisting = true
			}
			if startNeeded {
				currentConfig.Gotify.Enabled = true
				gCfg = currentConfig.Gotify
			}
			enabledSnapshot := currentConfig.Gotify.Enabled
			configMu.Unlock()

			if stale != nil {
				stale.Stop()
				if stoppedExisting {
					log.Printf("[GOTIFY] Stopped via API")
				}
			}

			needSave := stoppedExisting
			if startNeeded {
				dataDir := gCfg.DataDir
				if dataDir == "" {
					dataDir = "./gotify-data"
				}
				trackerPath := filepath.Join(dataDir, "notified-chapters.json")
				tracker := NewNotificationTracker(trackerPath)
				n := NewGotifyNotifier(gCfg, tracker)
				// Track via startDone so a concurrent Stop() (toggle-disable /
				// shutdown) waits for Start() before touching n.cmd.
				n.startDone.Add(1)
				startErr := n.Start()
				n.startDone.Done()
				if startErr != nil {
					log.Printf("[GOTIFY] Failed to start: %v", startErr)
					configMu.Lock()
					// Roll the optimistic enable back so the next toggle
					// retries from a clean state.
					if gotifyNotifier == nil {
						currentConfig.Gotify.Enabled = false
					}
					enabledSnapshot = currentConfig.Gotify.Enabled
					configMu.Unlock()
					c.JSON(500, gin.H{"error": "Failed to start Gotify: " + startErr.Error()})
					return
				}
				configMu.Lock()
				if gotifyNotifier == nil {
					gotifyNotifier = n
				} else {
					// Another toggle won the race; keep the winner and discard
					// this notifier rather than leaking a second child process.
					configMu.Unlock()
					n.Stop()
					configMu.Lock()
				}
				enabledSnapshot = currentConfig.Gotify.Enabled
				configMu.Unlock()
				needSave = true
				log.Printf("[GOTIFY] Started via API")
			}

			configMu.Lock()
			enabled := enabledSnapshot
			running := gotifyNotifier != nil && gotifyNotifier.isReady()
			configMu.Unlock()

			if needSave {
				if err := saveConfig(); err != nil {
					log.Printf("[CONFIG] Failed to save config after Gotify toggle: %v", err)
				}
			}

			c.JSON(200, gin.H{
				"enabled": enabled,
				"running": running,
			})
		})

		api.POST("/gotify/config", authCtx.adminGate(), func(c *gin.Context) {
			var req struct {
				DefaultPriority int `json:"default_priority,omitempty"`
				CooldownSec     int `json:"cooldown_sec,omitempty"`
			}
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(400, gin.H{"error": "Invalid request"})
				return
			}

			configMu.Lock()
			if req.DefaultPriority > 0 {
				currentConfig.Gotify.DefaultPriority = req.DefaultPriority
			}
			if req.CooldownSec > 0 {
				currentConfig.Gotify.CooldownSec = req.CooldownSec
			}
			cfg := currentConfig.Gotify
			gn := gotifyNotifier
			configMu.Unlock()

			if gn != nil {
				gn.UpdateConfig(cfg)
			}

			if err := saveConfig(); err != nil {
				log.Printf("[CONFIG] Failed to save config after Gotify config update: %v", err)
			}

			c.JSON(200, gin.H{
				"default_priority": cfg.DefaultPriority,
				"cooldown_sec":     cfg.CooldownSec,
			})
		})

		api.POST("/gotify/reset", authCtx.adminGate(), func(c *gin.Context) {
			// M10: same reason as the toggle handler — Stop() and Start() can
			// each block for seconds; they must not run under configMu, which
			// every API endpoint's config read needs.
			configMu.Lock()
			old := gotifyNotifier
			gotifyNotifier = nil
			currentConfig.Gotify.Enabled = true
			gCfg := currentConfig.Gotify
			configMu.Unlock()

			if old != nil {
				old.Stop()
			}

			dataDir := gCfg.DataDir
			if dataDir == "" {
				dataDir = "./gotify-data"
			}
			trackerPath := filepath.Join(dataDir, "notified-chapters.json")
			tracker := NewNotificationTracker(trackerPath)
			n := NewGotifyNotifier(gCfg, tracker)
			n.startDone.Add(1)
			startErr := n.Start()
			n.startDone.Done()
			if startErr != nil {
				log.Printf("[GOTIFY] Failed to restart: %v", startErr)
				c.JSON(500, gin.H{"error": "Failed to restart Gotify: " + startErr.Error()})
				return
			}
			configMu.Lock()
			if gotifyNotifier == nil {
				gotifyNotifier = n
			} else {
				// Another admin call published a notifier while we were
				// starting; keep the winner and don't leak a second child.
				configMu.Unlock()
				n.Stop()
				configMu.Lock()
			}
			cfg := currentConfig.Gotify
			configMu.Unlock()

			if err := saveConfig(); err != nil {
				log.Printf("[CONFIG] Failed to save config after Gotify reset: %v", err)
			}

			log.Printf("[GOTIFY] Reset via API")

			c.JSON(200, gin.H{
				"enabled":          true,
				"running":          true,
				"port":             cfg.Port,
				"default_priority": cfg.DefaultPriority,
				"cooldown_sec":     cfg.CooldownSec,
			})
		})

		// Gotify pending notifications â€” list chapters not yet notified
		api.GET("/gotify/pending", authCtx.userGate(), func(c *gin.Context) {
			gn := getGotifyNotifier()
			if gn == nil {
				c.JSON(200, gin.H{"pending": []interface{}{}, "count": 0})
				return
			}

			pending := gn.GetPendingNotifications(db)

			// Convert to JSON-friendly format
			items := make([]map[string]string, 0, len(pending))
			for _, nc := range pending {
				items = append(items, map[string]string{
					"series":  nc.Series,
					"chapter": nc.Chapter,
					"section": nc.Section,
				})
			}

			c.JSON(200, gin.H{
				"pending": items,
				"count":   len(items),
			})
		})

		// Gotify push pending — send notifications for all unnotified chapters
		// ASYNCHRONOUSLY. A dead Gotify sidecar costs ~10-20s per series; a
		// synchronous loop pinned the admin slot (and the 500 KB/s/slow-client
		// killer) for minutes. Progress is logged as each batch completes.
		api.POST("/gotify/push-pending", authCtx.adminGate(), func(c *gin.Context) {
			gn := getGotifyNotifier()
			if gn == nil {
				c.JSON(400, gin.H{"error": "Gotify not running"})
				return
			}

			go func() {
				sent := gn.PushPendingNotifications(db, getCurrentConfig())
				log.Printf("[GOTIFY] Push pending: %d batch notifications sent", sent)
			}()

			c.JSON(202, gin.H{
				"sent":    0,
				"queued":  true,
				"message": "Push queued — watch the server log for progress",
			})
		})

		// Discord status
		api.GET("/discord/status", authCtx.userGate(), func(c *gin.Context) {
			configMu.Lock()
			dcfg := currentConfig.Discord
			dn := discordNotifier
			configMu.Unlock()

			ready := dn != nil && dn.isReady()
			pendingCount := 0
			if dn != nil {
				pendingCount = len(dn.tracker.GetPending(db))
			}

			c.JSON(200, gin.H{
				"enabled":              dcfg.Enabled,
				"ready":                ready,
				"recipient_id":         dcfg.RecipientID,
				"cooldown_sec":         dcfg.CooldownSec,
				"pending_count":        pendingCount,
				"bot_token_configured": dcfg.BotToken != "",
			})
		})

		// Discord toggle
		api.POST("/discord/toggle", authCtx.adminGate(), func(c *gin.Context) {
			var req struct {
				Enabled bool `json:"enabled"`
			}
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(400, gin.H{"error": "Invalid request"})
				return
			}

			// M10 (Discord half): configMu only guards the pointer/config swap.
			// dn.Start() can spend up to 2x15s in HTTP timeouts validating the
			// token and resolving the DM channel; doing that under configMu
			// stalled every getCurrentConfig()/notifier reader — including
			// thumbnail workers — for the whole window. Start() outside the
			// lock (the notifier's own startMu serializes concurrent Starts;
			// Stop() only flips the ready flag, so no startDone tracking is
			// needed like gotify's child process).
			configMu.Lock()
			var staleDN *DiscordNotifier
			startNeeded := false
			stoppedExisting := false
			gotifyDataDir := currentConfig.Gotify.DataDir
			switch {
			case req.Enabled && discordNotifier != nil && !discordNotifier.isReady():
				// Present but not ready (e.g. a failed lazy Start() from
				// NotifyBatch): drop the stale notifier, start a fresh one.
				staleDN = discordNotifier
				discordNotifier = nil
				startNeeded = true
			case req.Enabled && discordNotifier == nil:
				startNeeded = true
			case !req.Enabled && discordNotifier != nil:
				staleDN = discordNotifier
				discordNotifier = nil
				currentConfig.Discord.Enabled = false
				stoppedExisting = true
			}
			if startNeeded {
				currentConfig.Discord.Enabled = true
			}
			dCfg := currentConfig.Discord
			enabledSnapshot := currentConfig.Discord.Enabled
			configMu.Unlock()

			if staleDN != nil {
				staleDN.Stop()
				if stoppedExisting {
					log.Printf("[DISCORD] Stopped via API")
				}
			}

			needSave := stoppedExisting
			if startNeeded {
				dataDir := gotifyDataDir
				if dataDir == "" {
					dataDir = "./gotify-data"
				}
				trackerPath := filepath.Join(dataDir, "notified-chapters.json")
				tracker := NewNotificationTracker(trackerPath)
				configMu.Lock()
				if gotifyNotifier != nil {
					gotifyNotifier.tracker = tracker
				}
				configMu.Unlock()
				dn := NewDiscordNotifier(dCfg, tracker)
				startErr := dn.Start() // outside configMu — network I/O
				if startErr != nil {
					log.Printf("[DISCORD] Failed to start: %v", startErr)
					configMu.Lock()
					// Roll the optimistic enable back so the next toggle
					// retries from a clean state.
					if discordNotifier == nil {
						currentConfig.Discord.Enabled = false
					}
					enabledSnapshot = currentConfig.Discord.Enabled
					configMu.Unlock()
					c.JSON(500, gin.H{"error": "Failed to start Discord: " + startErr.Error()})
					return
				}
				configMu.Lock()
				if discordNotifier == nil {
					discordNotifier = dn
				} else {
					// Another toggle won the race; keep the winner and
					// discard this notifier (Stop just clears ready).
					configMu.Unlock()
					dn.Stop()
					configMu.Lock()
				}
				enabledSnapshot = currentConfig.Discord.Enabled
				configMu.Unlock()
				needSave = true
				log.Printf("[DISCORD] Started via API")
			}

			configMu.Lock()
			enabled := enabledSnapshot
			ready := discordNotifier != nil && discordNotifier.isReady()
			configMu.Unlock()

			if needSave {
				if err := saveConfig(); err != nil {
					log.Printf("[CONFIG] Failed to save config after Discord toggle: %v", err)
				}
			}

			c.JSON(200, gin.H{
				"enabled": enabled,
				"ready":   ready,
			})
		})

		// Discord config
		api.POST("/discord/config", authCtx.adminGate(), func(c *gin.Context) {
			var req struct {
				BotToken    string `json:"bot_token,omitempty"`
				RecipientID string `json:"recipient_id,omitempty"`
				CooldownSec int    `json:"cooldown_sec,omitempty"`
			}
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(400, gin.H{"error": "Invalid request"})
				return
			}

			configMu.Lock()
			if req.BotToken != "" {
				currentConfig.Discord.BotToken = req.BotToken
			}
			if req.RecipientID != "" {
				currentConfig.Discord.RecipientID = req.RecipientID
			}
			if req.CooldownSec > 0 {
				currentConfig.Discord.CooldownSec = req.CooldownSec
			}
			cfg := currentConfig.Discord
			dn := discordNotifier
			configMu.Unlock()

			if dn != nil {
				dn.UpdateConfig(cfg)
			}

			if err := saveConfig(); err != nil {
				log.Printf("[CONFIG] Failed to save config after Discord config update: %v", err)
			}

			c.JSON(200, gin.H{
				"recipient_id":         cfg.RecipientID,
				"cooldown_sec":         cfg.CooldownSec,
				"bot_token_configured": cfg.BotToken != "",
			})
		})

		// Discord test
		api.POST("/discord/test", authCtx.adminGate(), func(c *gin.Context) {
			dn := getDiscordNotifier()
			if dn == nil {
				configMu.Lock()
				if currentConfig.Discord.BotToken == "" || currentConfig.Discord.RecipientID == "" {
					configMu.Unlock()
					c.JSON(400, gin.H{"error": "Discord bot token and recipient ID must be saved before testing"})
					return
				}
				currentConfig.Discord.Enabled = true
				dataDir := currentConfig.Gotify.DataDir
				if dataDir == "" {
					dataDir = "./gotify-data"
				}
				trackerPath := filepath.Join(dataDir, "notified-chapters.json")
				tracker := NewNotificationTracker(trackerPath)
				if gotifyNotifier != nil {
					gotifyNotifier.tracker = tracker
				}
				dn = NewDiscordNotifier(currentConfig.Discord, tracker)
				discordNotifier = dn
				configMu.Unlock()
			}
			if err := dn.SendTest(); err != nil {
				log.Printf("[DISCORD] Test failed: %v", err)
				c.JSON(500, gin.H{"error": err.Error()})
				return
			}
			log.Printf("[DISCORD] Test message sent")
			c.JSON(200, gin.H{"success": true})
		})

		// Discord pending
		api.GET("/discord/pending", authCtx.userGate(), func(c *gin.Context) {
			dn := getDiscordNotifier()
			if dn == nil {
				c.JSON(200, gin.H{"pending": []interface{}{}, "count": 0})
				return
			}
			pending := dn.tracker.GetPending(db)
			items := make([]map[string]string, 0, len(pending))
			for _, nc := range pending {
				items = append(items, map[string]string{
					"series":  nc.Series,
					"chapter": nc.Chapter,
					"section": nc.Section,
				})
			}
			c.JSON(200, gin.H{
				"pending": items,
				"count":   len(items),
			})
		})

		// Discord push pending — async for the same reason as Gotify
		// (lazy Start can burn 2x15s of HTTP timeouts; 429 backoff can add
		// minutes), and Discord's sendMu now only guards the HTTP attempt.
		api.POST("/discord/push-pending", authCtx.adminGate(), func(c *gin.Context) {
			dn := getDiscordNotifier()
			if dn == nil {
				c.JSON(400, gin.H{"error": "Discord not configured"})
				return
			}

			go func() {
				sent := dn.PushPendingNotifications(db, getCurrentConfig())
				log.Printf("[DISCORD] Push pending: %d batch notifications sent", sent)
			}()

			c.JSON(202, gin.H{
				"sent":    0,
				"queued":  true,
				"message": "Push queued — watch the server log for progress",
			})
		})

		// Thumbnail - async generation with disk caching (config-based sizing only)
		// No responsive parameters - those are handled by /api/media with nocache=1
		mediaAPI.GET("/thumbnail/*path", authCtx.mediaGate(), func(c *gin.Context) {
			relPath := strings.TrimPrefix(c.Param("path"), "/")
			section := c.DefaultQuery("section", SectionImages)
			// M4: fail closed if the resolved section has no library root (see
			// configuredSectionDir) — otherwise every Join below is CWD-relative.
			sectionRoot, ok := configuredSectionDir(cfg, section)
			if !ok {
				c.JSON(400, gin.H{"error": "Section not configured: " + section})
				return
			}
			cacheControl := authCtx.mediaCacheControl(section)

			debugLog("[API] /api/thumbnail/%s called from %s", relPath, c.ClientIP())

			// Validate path security
			sanitizedPath, err := SanitizePath(relPath)
			if err != nil {
				log.Printf("[THUMB ERROR] Path validation failed: %v", err)
				c.JSON(403, gin.H{"error": "Invalid path"})
				return
			}

			// Validate file type
			if err := ValidateFileType(sanitizedPath); err != nil {
				log.Printf("[THUMB ERROR] File type validation failed: %v", err)
				c.JSON(403, gin.H{"error": "File type not allowed"})
				return
			}

			// Sequence context from the gallery: when present, attach preload
			// headers so the browser starts fetching neighboring thumbnails.
			index, _ := strconv.Atoi(c.DefaultQuery("index", "-1"))
			total, _ := strconv.Atoi(c.DefaultQuery("total", "0"))
			nextPaths := c.QueryArray("nextPaths")
			prevPaths := c.QueryArray("prevPaths")
			attachPreload := cfg.EnablePreloading && index >= 0 && total > 0 &&
				(section == SectionImages || section == SectionHManga)

			// Thumbnails always use bucket 0 (config-based sizing via generateThumbnail)
			bucket := 0

			// Check cache first (fast path)
			cachePath, _, cacheHit := thumbnailPool.CheckCache(section, sanitizedPath, bucket)
			if cacheHit {
				debugLog("Thumbnail cache hit: %s", sanitizedPath)
				c.Header("X-Cache", "HIT")
				// Cache-hit thumbnails are always fetched via ?v=<mtime>-
				// stamped URLs (the client versions them from X-File-Mtime),
				// so `immutable` is safe here: an in-place edit changes the
				// mtime and thus the URL. H2: `immutable` is added HERE and
				// only here — mediaCacheControl must stay non-immutable for
				// the general path. M4: gated sections get private.
				cacheHitCC := cacheControl
				if i := strings.Index(cacheHitCC, "max-age="); i >= 0 {
					cacheHitCC = cacheHitCC[:i] + "max-age=604800, immutable"
				}
				c.Header("Cache-Control", cacheHitCC)
				setFileVersionHeaders(c, filepath.Join(cfg.Directories[section], sanitizedPath))
				if attachPreload {
					addPreloadHeadersWithCount(c, "/api/thumbnail", sanitizedPath, section, bucket, index, total, 1, nextPaths, prevPaths, 0, 0, 1)
				}
				c.File(cachePath)
				return
			}

			// PLACEHOLDER: a cached broken-image thumb for an undecodable
			// source. Serve it immediately (no 2s poll, no 202 churn, no
			// full-size stream of a corrupt file). Regeneration IS retried
			// (self-healing for transient failures like a file locked by an
			// in-progress download) but throttled two ways: at most one job
			// per source can be in flight (TrySubmit dedups — the old raw
			// Submit re-queued a fresh decode for EVERY page view), and while
			// the placeholder is fresher than the backoff window a retry is
			// almost certainly going to fail again, so we skip queueing it.
			// Without this, a permanently-undecodable book (or dead mount)
			// burned the entire thumbnail tier on 60-s failing jobs every
			// page turn. A successful retry writes the real thumb and removes
			// the placeholder.
			if thumbnailPool.isPlaceholderCached(section, sanitizedPath) {
				placeholderPath := thumbnailPool.placeholderCachePath(section, sanitizedPath)
				const phRegenBackoff = 5 * time.Minute
				needRegen := true
				if info, err := os.Stat(placeholderPath); err == nil && time.Since(info.ModTime()) < phRegenBackoff {
					needRegen = false
				}
				if needRegen {
					if _, err := os.Stat(filepath.Join(sectionRoot, sanitizedPath)); err == nil {
						if err := thumbnailPool.TrySubmit(ThumbnailJob{
							OriginalPath: sanitizedPath,
							Section:      section,
							Bucket:       bucket,
							Result:       make(chan ThumbnailResult, 1),
						}); err != nil {
							debugLog("Placeholder regen skipped for %s: %v", sanitizedPath, err)
						}
					}
				}
				c.Header("X-Cache", "PLACEHOLDER")
				c.Header("Cache-Control", "no-store")
				setFileVersionHeaders(c, filepath.Join(cfg.Directories[section], sanitizedPath))
				c.File(placeholderPath)
				return
			}

			// Deferred generation: submit the job (or join an in-flight one —
			// TrySubmit dedups by section|path|bucket), then poll the cache
			// for up to 2s and serve the transcoded thumb as soon as it
			// exists. Serving the original full-size file here is not an
			// option — it defeats transcoded thumbnails (mobile memory
			// footprint) — and an immediate 202 forces the client into retry
			// flapping. The poll-instead-of-channel-wait is required because
			// a deduped request's own resultChan never receives (the
			// in-flight job writes to ITS channel); polling the shared cache
			// works for every requester.
			job := ThumbnailJob{
				OriginalPath: sanitizedPath,
				Section:      section,
				Bucket:       bucket, // 0 = use config-based sizing
				Result:       make(chan ThumbnailResult, 1),
			}

			submitted := true
			if err := thumbnailPool.TrySubmit(job); err != nil {
				log.Printf("[THUMB] Deferred generation skipped (queue unavailable): %v", err)
				submitted = false
			}

			// Bounded cache poll (2s, 100ms cadence). The deduped in-flight
			// job usually lands the file well within the window.
			var servedPath string
			if submitted {
				deadline := time.After(2 * time.Second)
				tick := time.NewTicker(100 * time.Millisecond)
				defer tick.Stop()
			poll:
				for {
					select {
					case <-deadline:
						break poll
					case <-tick.C:
						if cachePath, _, cacheHit := thumbnailPool.CheckCache(section, sanitizedPath, bucket); cacheHit {
							servedPath = cachePath
							break poll
						}
					}
				}
			}

			if servedPath != "" {
				c.Header("X-Cache", "GENERATED")
				cacheHitCC := cacheControl
				if i := strings.Index(cacheHitCC, "max-age="); i >= 0 {
					cacheHitCC = cacheHitCC[:i] + "max-age=604800, immutable"
				}
				c.Header("Cache-Control", cacheHitCC)
				setFileVersionHeaders(c, filepath.Join(cfg.Directories[section], sanitizedPath))
				if attachPreload {
					addPreloadHeadersWithCount(c, "/api/thumbnail", sanitizedPath, section, bucket, index, total, 1, nextPaths, prevPaths, 0, 0, 1)
				}
				c.File(servedPath)
				return
			}

			// Not ready within the poll window (slow disk, huge image, busy pool,
			// dead mount): answer 202 and let the client retry. There is
			// deliberately NO full-size fallback here — streaming an original in
			// place of a thumbnail defeats transcoding entirely (mobile memory
			// footprint, gallery bandwidth), and a source that can never produce
			// a thumb lands on the PLACEHOLDER branch above, so reaching here
			// genuinely means "still working, ask again shortly".
			c.Header("X-Cache", "DEFERRED")
			c.Header("Cache-Control", "no-store")
			setFileVersionHeaders(c, filepath.Join(cfg.Directories[section], sanitizedPath))
			if attachPreload {
				addPreloadHeadersWithCount(c, "/api/thumbnail", sanitizedPath, section, bucket, index, total, 1, nextPaths, prevPaths, 0, 0, 1)
			}
			c.Header("Retry-After", "1")
			c.JSON(202, gin.H{"status": "generating"})
		})

		// HEAD handler for thumbnail preload headers
		mediaAPI.HEAD("/thumbnail/*path", authCtx.mediaGate(), func(c *gin.Context) {
			// For HEAD requests, just return headers without body
			// Parse same parameters as GET
			relPath := strings.TrimPrefix(c.Param("path"), "/")
			section := c.DefaultQuery("section", SectionImages)
			width, _ := strconv.Atoi(c.DefaultQuery("width", "0"))
			height, _ := strconv.Atoi(c.DefaultQuery("height", "0"))
			dpr, _ := strconv.ParseFloat(c.DefaultQuery("dpr", "1.0"), 64)
			if dpr <= 0 {
				dpr = 1.0
			}

			// Calculate bucket
			var bucket int
			if width > 0 || height > 0 {
				scaledWidth := int(float64(width) * dpr)
				scaledHeight := int(float64(height) * dpr)
				bucket = calculateBucket(scaledWidth, scaledHeight, cfg.ResponsiveBuckets)
			}

			// Validate and check cache
			sanitizedPath, err := SanitizePath(relPath)
			if err != nil {
				c.Status(404)
				return
			}

			if err := ValidateFileType(sanitizedPath); err != nil {
				c.Status(404)
				return
			}

			cachePath, actualBucket, cacheHit := thumbnailPool.CheckCache(section, sanitizedPath, bucket)
			if cacheHit {
				if info, err := os.Stat(cachePath); err == nil {
					c.Header("Content-Type", "image/jpeg")
					c.Header("Content-Length", strconv.FormatInt(info.Size(), 10))
					c.Header("X-Cache", "HIT")
					c.Header("X-Image-Bucket", strconv.Itoa(actualBucket))
					c.Status(200)
					return
				}
			}

			c.Status(404)
		})

		// Media streaming with security validation and mobile preloading
		// Supports nocache=1 for memory-only responsive images (used by modal)
		mediaAPI.GET("/media/*path", authCtx.mediaGate(), MediaSafetyHeaders(), func(c *gin.Context) {
			relPath := strings.TrimPrefix(c.Param("path"), "/")
			section := c.DefaultQuery("section", SectionImages)

			// Parse responsive/preloading parameters
			width, _ := strconv.Atoi(c.DefaultQuery("width", "0"))
			height, _ := strconv.Atoi(c.DefaultQuery("height", "0"))
			dpr, _ := strconv.ParseFloat(c.DefaultQuery("dpr", "1.0"), 64)
			if dpr <= 0 {
				dpr = 1.0
			}
			index, _ := strconv.Atoi(c.DefaultQuery("index", "-1"))
			total, _ := strconv.Atoi(c.DefaultQuery("total", "0"))
			fullSize := c.DefaultQuery("fullSize", "") == "1"
			nocache := c.DefaultQuery("nocache", "") == "1" // Memory-only mode

			// Validate section
			if cfg.Directories[section] == "" {
				c.JSON(400, gin.H{"error": "Invalid or unconfigured section: " + section})
				return
			}

			// M4: gated sections get private cache headers so shared HTTP
			// caches never store authenticated responses.
			cacheControl := authCtx.mediaCacheControl(section)

			// Validate path security
			sanitizedPath, err := SanitizePath(relPath)
			if err != nil {
				c.JSON(403, gin.H{"error": "Invalid path"})
				return
			}

			// Validate file type
			if err := ValidateFileType(sanitizedPath); err != nil {
				c.JSON(403, gin.H{"error": "File type not allowed"})
				return
			}

			// Only search in the specified section's directory
			dir := cfg.Directories[section]
			candidate := filepath.Join(dir, sanitizedPath)
			info, err := os.Stat(candidate)
			if err != nil {
				c.JSON(404, gin.H{"error": "Not found"})
				return
			}

			ext := strings.ToLower(filepath.Ext(candidate))
			contentType := mime.TypeByExtension(ext)
			if contentType == "" {
				contentType = "application/octet-stream"
			}
			c.Header("Content-Type", contentType)

			// Skip responsive resizing for videos and animated formats (GIF).
			// These must be served as-is in the media endpoint â€” they are not
			// resized or re-encoded. Videos and animated images are only
			// suitable for streaming to a client, not for image processing.
			isAnimatedFormat := ext == ".gif"
			isVideoMedia := isVideoFile(candidate)
			if isVideoMedia || isAnimatedFormat {
				// Serve original file without any resizing or re-encoding
				c.Header("Content-Length", strconv.FormatInt(info.Size(), 10))
				c.Header("Cache-Control", cacheControl)
				setFileVersionHeadersFromInfo(c, info)
				if isVideoMedia {
					c.Header("X-Cache", "VIDEO-ORIGINAL")
				} else {
					c.Header("X-Cache", "ANIMATED-ORIGINAL")
				}
				c.File(candidate)
				return
			}

			// Set cache headers for images - cache for 7 days
			// Versioned via X-File-Mtime (the client appends ?v=<mtime> when it
			// knows the mtime) â€” paths are mutable, so never mark immutable.
			c.Header("Cache-Control", cacheControl)
			c.Header("Vary", "Accept-Encoding")
			setFileVersionHeadersFromInfo(c, info)

			// Calculate bucket for responsive images (optional for media)
			// Both manga and h-manga benefit from viewport-based responsive sizing
			// since their pages are typically high-resolution images
			var bucket int
			if !fullSize && !isVideoMedia && !isAnimatedFormat && (width > 0 || height > 0) {
				scaledWidth := int(float64(width) * dpr)
				scaledHeight := int(float64(height) * dpr)
				bucket = calculateBucket(scaledWidth, scaledHeight, cfg.ResponsiveBuckets)
			}

			// Determine preload count based on device type and client preference
			isMobile := isMobileUserAgent(c.Request.UserAgent())
			preloadCount := cfg.PreloadDesktopDefault
			if isMobile {
				preloadCount = cfg.PreloadMobileDefault
			}

			// Check if client requested a specific preload count
			clientPreloadCount, _ := strconv.Atoi(c.DefaultQuery("preloadCount", "0"))
			if clientPreloadCount > 0 {
				// Use client's requested count, but cap at max
				preloadCount = clientPreloadCount
				debugLog("[PRELOAD] Using client-requested preload count: %d", preloadCount)
			}

			// Cap at max preload count
			if cfg.MaxPreloadCount > 0 && preloadCount > cfg.MaxPreloadCount {
				debugLog("[PRELOAD] Capping at max: %d", cfg.MaxPreloadCount)
				preloadCount = cfg.MaxPreloadCount
			}

			debugLog("[PRELOAD] Final preload count: %d (isMobile: %v)", preloadCount, isMobile)

			// If nocache=1, stream responsive image directly to the client.
			// This is used by the modal for viewport-sized images and by the reader
			// for manga/h-manga pages to avoid caching per-viewport disk variants.
			//
			// Unlike the old approach (generateResponsiveImage + c.Data) which buffered
			// the entire image in memory before sending, streamResponsiveImage encodes
			// and streams in real-time via chunked transfer encoding. This eliminates
			// the latency of waiting for the full encode before the browser sees any
			// data, enabling incremental/progressive rendering as bytes arrive.
			if nocache && bucket > 0 && !fullSize && !isVideoMedia && !isAnimatedFormat {
				nextPaths := c.QueryArray("nextPaths")
				prevPaths := c.QueryArray("prevPaths")
				streamResponsiveImage(c.Request.Context(), c, candidate, width, height, dpr, cfg, sanitizedPath, section, bucket, index, total, preloadCount, nextPaths, prevPaths, cacheControl)
				return
			}

			// If responsive sizing requested and not fullSize, try to serve cached responsive version.
			// Manga and H-Manga use the nocache in-memory path instead of disk-caching
			// per-viewport variants, so they skip this disk-cache branch entirely.
			isMangaLikeSection := section == SectionManga || section == SectionHManga
			if bucket > 0 && !fullSize && !isMangaLikeSection && !isVideoMedia && !isAnimatedFormat {
				// Check for cached responsive version using thumbnail pool
				cachePath, actualBucket, cacheHit := thumbnailPool.CheckCache(section, sanitizedPath, bucket)
				if cacheHit {
					if cacheInfo, err := os.Stat(cachePath); err == nil {
						c.Header("Content-Length", strconv.FormatInt(cacheInfo.Size(), 10))
						c.Header("X-Cache", "HIT")
						c.Header("X-Image-Bucket", strconv.Itoa(actualBucket))
						c.Header("Cache-Control", cacheControl)

						// Add preload headers for images and h-manga sections
						if cfg.EnablePreloading && index >= 0 && total > 0 && (section == SectionImages || section == SectionHManga) {
							nextPaths := c.QueryArray("nextPaths")
							prevPaths := c.QueryArray("prevPaths")
							addPreloadHeadersWithCount(c, "/api/media", sanitizedPath, section, actualBucket, index, total, preloadCount, nextPaths, prevPaths, width, height, dpr)
						}

						c.File(cachePath)
						return
					}
				}

				// Deferred generation (stale-while-revalidate): submit the job
				// and serve the original immediately â€” a request goroutine must
				// never block on the thumbnail pool.
				job := ThumbnailJob{
					OriginalPath: sanitizedPath,
					Section:      section,
					Width:        width,
					Height:       height,
					Bucket:       bucket,
					Result:       make(chan ThumbnailResult, 1),
				}
				if err := thumbnailPool.TrySubmit(job); err != nil {
					log.Printf("[MEDIA] Deferred responsive generation skipped (queue unavailable): %v", err)
				}

				c.Header("Content-Length", strconv.FormatInt(info.Size(), 10))
				c.Header("X-Cache", "DEFERRED")
				c.Header("Cache-Control", "no-store")

				// Add preload headers for images and h-manga sections
				if cfg.EnablePreloading && index >= 0 && total > 0 && (section == SectionImages || section == SectionHManga) {
					nextPaths := c.QueryArray("nextPaths")
					prevPaths := c.QueryArray("prevPaths")
					addPreloadHeadersWithCount(c, "/api/media", sanitizedPath, section, bucket, index, total, preloadCount, nextPaths, prevPaths, width, height, dpr)
				}

				c.File(candidate)
				return
			}

			// Serve original file (fullSize or no responsive params)
			c.Header("Content-Length", strconv.FormatInt(info.Size(), 10))

			// Add preload headers for mobile if enabled (even for original files)
			// Calculate responsive bucket for preload URLs even if current image is served at original size
			var preloadBucket int
			if width > 0 || height > 0 {
				scaledWidth := int(float64(width) * dpr)
				scaledHeight := int(float64(height) * dpr)
				preloadBucket = calculateBucket(scaledWidth, scaledHeight, cfg.ResponsiveBuckets)
			}
			if cfg.EnablePreloading && index >= 0 && total > 0 && (section == SectionImages || section == SectionHManga) {
				nextPaths := c.QueryArray("nextPaths")
				prevPaths := c.QueryArray("prevPaths")
				addPreloadHeadersWithCount(c, "/api/media", sanitizedPath, section, preloadBucket, index, total, preloadCount, nextPaths, prevPaths, width, height, dpr)
			}

			c.File(candidate)
		})

		// HEAD handler for /api/media - returns headers without body for preloading
		mediaAPI.HEAD("/media/*path", authCtx.mediaGate(), MediaSafetyHeaders(), func(c *gin.Context) {
			relPath := strings.TrimPrefix(c.Param("path"), "/")
			section := c.DefaultQuery("section", SectionImages)
			// M4: mirror the GET /media guard — an unconfigured default section
			// would make the Join below CWD-relative.
			if _, ok := configuredSectionDir(cfg, section); !ok {
				c.JSON(400, gin.H{"error": "Section not configured: " + section})
				return
			}
			// No Cache-Control header here: HEAD bodies are empty, and the
			// gating decision was already made by mediaGate.

			// Parse parameters
			width, _ := strconv.Atoi(c.DefaultQuery("width", "0"))
			height, _ := strconv.Atoi(c.DefaultQuery("height", "0"))
			dpr, _ := strconv.ParseFloat(c.DefaultQuery("dpr", "1.0"), 64)
			if dpr <= 0 {
				dpr = 1.0
			}
			nocache := c.DefaultQuery("nocache", "") == "1"

			// Parse sequence context for preloading
			index, _ := strconv.Atoi(c.DefaultQuery("index", "-1"))
			total, _ := strconv.Atoi(c.DefaultQuery("total", "0"))
			nextPaths := c.QueryArray("nextPaths")
			prevPaths := c.QueryArray("prevPaths")

			// Calculate bucket
			var bucket int
			if width > 0 || height > 0 {
				scaledWidth := int(float64(width) * dpr)
				scaledHeight := int(float64(height) * dpr)
				bucket = calculateBucket(scaledWidth, scaledHeight, cfg.ResponsiveBuckets)
			}

			// Validate path
			sanitizedPath, err := SanitizePath(relPath)
			if err != nil {
				c.Status(404)
				return
			}

			if err := ValidateFileType(sanitizedPath); err != nil {
				c.Status(404)
				return
			}

			dir := cfg.Directories[section]
			candidate := filepath.Join(dir, sanitizedPath)
			info, err := os.Stat(candidate)
			if err != nil {
				c.Status(404)
				return
			}

			ext := strings.ToLower(filepath.Ext(candidate))
			contentType := mime.TypeByExtension(ext)
			if contentType == "" {
				contentType = "application/octet-stream"
			}

			// Add preload headers if sequence context is provided
			if cfg.EnablePreloading && index >= 0 && total > 0 && (section == SectionImages || section == SectionHManga) {
				// Calculate responsive bucket for preload URLs
				var bucket int
				if width > 0 || height > 0 {
					scaledWidth := int(float64(width) * dpr)
					scaledHeight := int(float64(height) * dpr)
					bucket = calculateBucket(scaledWidth, scaledHeight, cfg.ResponsiveBuckets)
				}

				// Determine preload count based on device type and client preference
				isMobile := isMobileUserAgent(c.Request.UserAgent())
				preloadCount := cfg.PreloadDesktopDefault
				if isMobile {
					preloadCount = cfg.PreloadMobileDefault
				}

				// Check if client requested a specific preload count
				clientPreloadCount, _ := strconv.Atoi(c.DefaultQuery("preloadCount", "0"))
				if clientPreloadCount > 0 {
					preloadCount = clientPreloadCount
					debugLog("[PRELOAD HEAD] Using client-requested preload count: %d", preloadCount)
				}

				if cfg.MaxPreloadCount > 0 && preloadCount > cfg.MaxPreloadCount {
					debugLog("[PRELOAD HEAD] Capping at max: %d", cfg.MaxPreloadCount)
					preloadCount = cfg.MaxPreloadCount
				}

				debugLog("[PRELOAD HEAD] Final preload count: %d", preloadCount)

				addPreloadHeadersWithCount(c, "/api/media", sanitizedPath, section, bucket, index, total, preloadCount, nextPaths, prevPaths, width, height, dpr)
			}

			// For nocache=1, the GET handler generates responsive images in memory.
			// We cannot predict the exact size, so return minimal headers and let
			// the client discover the actual size from the GET response.
			if nocache {
				c.Header("Content-Type", contentType)
				c.Header("X-Cache", "MEMORY-ONLY")
				// Stamp X-File-Mtime so the client's HEAD-based mtime
				// discovery (reader/modal preload flows) can version URLs.
				setFileVersionHeadersFromInfo(c, info)
				if bucket > 0 {
					c.Header("X-Image-Bucket", strconv.Itoa(bucket))
				}
				c.Status(200)
				return
			}

			// No responsive bucket or fullSize â€” return original file info
			if bucket == 0 {
				c.Header("Content-Type", contentType)
				c.Header("Content-Length", strconv.FormatInt(info.Size(), 10))
				setFileVersionHeadersFromInfo(c, info)
				c.Status(200)
				return
			}

			// Check for cached responsive version
			cachePath, actualBucket, cacheHit := thumbnailPool.CheckCache(section, sanitizedPath, bucket)
			if cacheHit {
				if cacheInfo, err := os.Stat(cachePath); err == nil {
					c.Header("Content-Type", contentType)
					c.Header("Content-Length", strconv.FormatInt(cacheInfo.Size(), 10))
					c.Header("X-Cache", "HIT")
					c.Header("X-Image-Bucket", strconv.Itoa(actualBucket))
					setFileVersionHeadersFromInfo(c, info)
					c.Status(200)
					return
				}
			}

			// No cache available
			c.Header("Content-Type", contentType)
			setFileVersionHeadersFromInfo(c, info)
			c.Header("Content-Length", strconv.FormatInt(info.Size(), 10))
			c.Status(200)
		})
	}

	r.NoRoute(func(c *gin.Context) {
		path := c.Request.URL.Path
		debugLog("Static file request: %s", path)

		// Skip API routes
		if strings.HasPrefix(path, "/api/") {
			c.JSON(404, gin.H{"error": "Not found"})
			return
		}

		// Use SanitizePath for consistent path validation
		sanitizedPath, err := SanitizePath(strings.TrimPrefix(path, "/"))
		if err != nil {
			c.JSON(403, gin.H{"error": "Forbidden"})
			return
		}

		// Convert to OS path
		cleanPath := filepath.FromSlash(sanitizedPath)

		// Get executable directory
		execPath, err := os.Executable()
		if err != nil {
			c.JSON(500, gin.H{"error": "Internal server error"})
			return
		}
		execDir := filepath.Dir(execPath)

		// Build full path to web/ subdirectory
		baseDir := filepath.Join(execDir, "web")
		fullPath := filepath.Join(baseDir, cleanPath)
		debugLog("Looking for file at: %s", fullPath)

		// Check if file exists
		info, err := os.Stat(fullPath)
		if err == nil && !info.IsDir() {
			// Stream the file directly without loading it entirely into memory.
			// This prevents high memory usage when serving large static files
			// concurrently to multiple clients.
			ext := strings.ToLower(filepath.Ext(fullPath))
			contentType := "application/octet-stream"
			switch ext {
			case ".js":
				contentType = "application/javascript; charset=utf-8"
			case ".css":
				contentType = "text/css; charset=utf-8"
			case ".json":
				contentType = "application/json; charset=utf-8"
			case ".svg":
				contentType = "image/svg+xml"
			case ".html", ".htm":
				contentType = "text/html; charset=utf-8"
			default:
				contentType = mime.TypeByExtension(ext)
				if contentType == "" {
					contentType = "application/octet-stream"
				}
			}

			c.Header("Content-Type", contentType)
			// Prevent aggressive browser caching of JS/CSS/HTML files.
			// Chromium caches ES modules independently of the service worker,
			// so explicit no-cache headers ensure browsers revalidate on each load.
			// Combined with the SW's network-first strategy for JS and the
			// ?v=N query string on the entry script, this ensures stale modules
			// are refreshed on each page visit.
			switch ext {
			case ".js", ".mjs", ".css", ".html", ".htm":
				c.Header("Cache-Control", "no-cache, must-revalidate")
			default:
				// Other static assets (images, fonts, etc.) can be cached longer
				c.Header("Cache-Control", "public, max-age=3600")
			}
			c.File(fullPath)
			return
		}

		// For directories, try index.html
		if info != nil && info.IsDir() {
			indexPath := filepath.Join(fullPath, "index.html")
			if _, err := os.Stat(indexPath); err == nil {
				c.Header("Content-Type", "text/html; charset=utf-8")
				c.File(indexPath)
				return
			}
		}

		// Default to index.html for SPA routing
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.Header("Cache-Control", "no-cache, must-revalidate")
		c.File(filepath.Join(baseDir, "index.html"))
	})

	// Start server with graceful shutdown
	// Server timeouts prevent slow clients from holding connections indefinitely.
	// WriteTimeout is 0 (disabled) because media streams can take arbitrarily long.
	// Instead, MinWriteRateMiddleware only evicts stalled (zero-progress) or
	// sub-floor trickle connections; progressing streams stay alive regardless
	// of duration.
	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Port),
		Handler:           r,
		ReadTimeout:       30 * time.Second,  // Time allowed to read the full request (including body)
		WriteTimeout:      0,                 // Disabled â€” MinWriteRateMiddleware handles slow writes
		IdleTimeout:       120 * time.Second, // Time to keep keep-alive connections alive between requests
		ReadHeaderTimeout: 10 * time.Second,  // Time allowed to read request headers
	}

	// serverReady is closed once the listening socket is bound, signaling the
	// tray (and any auto-open behavior) that the HTTP server can accept
	// connections. This prevents "Open in Browser" from opening a URL before
	// the server is reachable, which let a service-worker-cached shell render
	// with no server data.
	serverReady := make(chan struct{})

	// Bind the listening socket explicitly so we know the port is bound the
	// moment net.Listen returns â€” this gives a reliable "server ready" signal
	// for the tray's "Open in Browser" action, so it never opens a browser
	// before the server can actually accept connections (which previously let
	// a service-worker-cached shell render with no server data).
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.Port))
	if err != nil {
		// In tray mode (GUI-subsystem build) there is no console, so a plain
		// log.Fatalf would be invisible (written only to server.log) and the
		// app would appear to do nothing. Surface the error in a dialog first
		// so the user sees e.g. "port 3000 already in use" and can act, then
		// exit. Flush the log so the failure is also recorded in server.log.
		msg := fmt.Sprintf("Failed to listen on port %d: %v\n\n"+
			"Another process may already be using this port. Try a different port with -port=<n>.", cfg.Port, err)
		log.Printf("[FATAL] %s", msg)
		if useTrayEarly {
			showFatalError(msg)
		}
		os.Exit(1)
	}
	log.Printf("Server ready at http://localhost:%d", cfg.Port)
	close(serverReady) // signal the tray that the HTTP server is accepting connections

	// Pre-warm the thumbnail disk cache for every section after startup:
	// whichever path populated the DB (index load, full scan, or background
	// scan), a fresh deployment has ZERO thumbnails on disk and the first
	// browse would stream originals — or, since full-size fallbacks were
	// removed, show placeholders until generation catches up. Bulk-
	// generating from the audit gets the disk cache warm before users
	// browse, identically for images, manga, and h-manga.
	go func() {
		for section := range cfg.Directories {
			if section == "" {
				continue
			}
			// Stagger against startup scans: a bulk warm-up racing a full
			// section scan doubles the disk load exactly when the server is
			// first reachable. Wait (bounded) for any scan/verify in flight
			// for this section before auditing and feeding the pool.
			for waited := 0; db.IsScanning(section) && waited < 300; waited++ {
				time.Sleep(time.Second)
			}
			audit, _ := thumbnailPool.AuditSection(section, db)
			if audit.Missing == 0 {
				continue
			}
			log.Printf("[THUMB] Pre-warming %d thumbnails for %s (startup)", audit.Missing, section)
			prewarmThumbnails(thumbnailPool, section, audit.MissingFiles)
			log.Printf("[THUMB] Pre-warm complete for %s", section)
		}
	}()

	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server error: %v", err)
		}
	}()

	// Run pending v1â†’v2 hash migrations in the background.
	// These are enqueued during index loading when a v1 index is found.
	// By deferring migration until after the server starts listening,
	// we avoid blocking startup for minutes while hashing thousands of
	// files on a network drive. The server serves data without hashes
	// (dedup is disabled) until migration completes, then saves the v2
	// index so the next startup is instant.
	if len(pendingMigrations) > 0 {
		go func() {
			for _, task := range pendingMigrations {
				log.Printf("[MIGRATE] Starting background hash migration for section %q", task.section)
				start := time.Now()
				migrateFileHashes(db, task.section, task.dir)
				// Persist the migrated index as v2 so we don't re-hash on next startup
				if err := saveSectionIndex(getCurrentConfig(), db, task.section); err != nil {
					log.Printf("[MIGRATE] Warning: failed to save migrated index for %q: %v", task.section, err)
				} else {
					log.Printf("[MIGRATE] Saved v2 index for section %q (took %v)", task.section, time.Since(start))
				}
			}
		}()
	}

	// Wait for quit signal (from tray, Ctrl+C, or termination)
	quitCh := make(chan struct{})
	var quitOnce sync.Once
	triggerQuit := func() {
		quitOnce.Do(func() { close(quitCh) })
	}

	useTray := !*daemon && !*noTray

	if useTray {
		preventConsoleClose(triggerQuit)
		// Wire the synchronous index-flush hook used by the CTRL_CLOSE_EVENT
		// handler so pending debounced saves are persisted before the OS can
		// hard-kill the process (~5s deadline). cfg and db are in scope here.
		triggerShutdownFlush = func() { flushPendingIndexSaves(cfg, db) }
		// This app is built as a GUI-subsystem binary (-H windowsgui) in tray
		// mode, so there is NO console window â€” the app lives entirely in the
		// system tray. That means: no taskbar item ever appears (no window),
		// the X-button-can-kill-the-app problem is eliminated (no console X),
		// and "Show Window" / "Hide Window" show/hide an on-demand console
		// for live log viewing. Logs go to server.log next to the exe.
		log.Println("[TRAY] Running in tray mode (no console window) â€” control via the tray icon: Show Window / Hide Window / Open in Browser / Quit")
		// One-time first-run notice so existing upgraders (accustomed to a
		// console window) learn the app is now tray-only. Gated by a marker
		// file; silent on subsequent runs.
		showFirstRunNotice()
		go func() {
			runTray(cfg.Port, serverReady, quitCh, triggerQuit)
		}()
		// hideConsoleWindow is a no-op when there is no console (GUI-subsystem
		// build), but kept for the -notray/console case where a console exists.
		hideConsoleWindow()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	select {
	case <-quitCh:
		log.Println("[TRAY] Quit requested from system tray")
	case sig := <-sigCh:
		log.Printf("[SIGNAL] Received signal: %v", sig)
	}

	showConsoleWindow()
	log.Println("Shutting down...")

	// Graceful shutdown with 5 second timeout
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("Server forced to shutdown: %v", err)
	}

	// Stop notification notifiers. Snapshot pointers under configMu.
	configMu.Lock()
	gn := gotifyNotifier
	dn := discordNotifier
	configMu.Unlock()
	if gn != nil {
		gn.Stop()
	}
	if dn != nil {
		dn.Stop()
	}

	thumbnailPool.Stop()
	rateLimiter.Stop()

	log.Println("Server gracefully stopped")
	// NOTE: trayLogFile and its buffered writer are closed via the defer
	// registered in the tray-mode log setup block above.
}
