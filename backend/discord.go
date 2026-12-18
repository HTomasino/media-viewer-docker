package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const discordAPIBase = "https://discord.com/api/v10"

// DiscordConfig holds the user-visible settings for the Discord notifier.
type DiscordConfig struct {
	Enabled     bool   `json:"enabled"`
	BotToken    string `json:"bot_token"`
	RecipientID string `json:"recipient_id"`
	CooldownSec int    `json:"cooldown_sec"`
}

// rateLimitBucket tracks Discord's per-bucket rate-limit reset time.
type rateLimitBucket struct {
	resetAt time.Time
}

// DiscordNotifier pushes new manga chapter notifications to a Discord user DM
// using a bot token. It is lazy-starting: Start() runs on first send or toggle.
type DiscordNotifier struct {
	// stateMu guards config and channelID (M7): UpdateConfig writes them from
	// the admin API while notification goroutines read them.
	stateMu  sync.RWMutex
	config   DiscordConfig
	channelID string

	client      *http.Client
	tracker     *NotificationTracker
	cooldown    sync.Map
	rateBuckets map[string]*rateLimitBucket
	rateMu      sync.Mutex
	ready       uint32
	// startMu guards lazy initialization so concurrent NotifyBatch calls don't
	// both attempt to validate the token and create a DM channel.
	startMu sync.Mutex
	// sendMu serializes all Discord HTTP requests per notifier so the bucket
	// tracking logic doesn't race with itself.
	sendMu sync.Mutex
}

// discordState is an immutable snapshot of the notifier's mutable fields so a
// notification can't observe a half-applied config update (M7).
type discordState struct {
	config    DiscordConfig
	channelID string
}

func (n *DiscordNotifier) loadState() discordState {
	n.stateMu.RLock()
	defer n.stateMu.RUnlock()
	return discordState{config: n.config, channelID: n.channelID}
}

func (n *DiscordNotifier) storeState(st discordState) {
	n.stateMu.Lock()
	n.config = st.config
	n.channelID = st.channelID
	n.stateMu.Unlock()
}

// NewDiscordNotifier creates a notifier. It does not perform network calls.
func NewDiscordNotifier(cfg DiscordConfig, tracker *NotificationTracker) *DiscordNotifier {
	return &DiscordNotifier{
		config:      cfg,
		client:      &http.Client{Timeout: 15 * time.Second},
		tracker:     tracker,
		rateBuckets: make(map[string]*rateLimitBucket),
	}
}

// IsEnabled reports whether Discord notifications are enabled in config.
func (n *DiscordNotifier) IsEnabled() bool {
	return n.loadState().config.Enabled
}

// isReady reports whether Start() has validated the token and cached a DM channel.
func (n *DiscordNotifier) isReady() bool {
	return atomic.LoadUint32(&n.ready) == 1
}

// Start validates the bot token and resolves the DM channel for RecipientID.
// It is safe to call multiple times; once ready, subsequent calls are no-ops.
func (n *DiscordNotifier) Start() error {
	n.startMu.Lock()
	defer n.startMu.Unlock()
	if n.isReady() {
		return nil
	}
	st := n.loadState() // M7
	if !st.config.Enabled || st.config.BotToken == "" {
		return fmt.Errorf("discord not configured")
	}

	// Validate token by fetching the bot's own user info.
	var me struct {
		ID string `json:"id"`
	}
	if err := n.discordRequest("GET", "/users/@me", nil, &me); err != nil {
		return fmt.Errorf("token validation failed: %w", err)
	}
	log.Printf("[DISCORD] Token validated (bot user %s)", me.ID)

	// Resolve or create the DM channel for the recipient.
	if st.config.RecipientID == "" {
		return fmt.Errorf("recipient_id not configured")
	}
	channel, err := n.createDMChannel(st.config.RecipientID)
	if err != nil {
		return fmt.Errorf("failed to resolve DM channel: %w", err)
	}
	// Publish the channel atomically with the config it was derived from (M7).
	st.channelID = channel
	n.storeState(st)
	atomic.StoreUint32(&n.ready, 1)
	log.Printf("[DISCORD] DM channel cached: %s", channel)
	return nil
}

// Stop clears the ready state so the notifier short-circuits until restarted.
func (n *DiscordNotifier) Stop() {
	atomic.StoreUint32(&n.ready, 0)
}

// UpdateConfig updates the config and clears ready state if the recipient changed.
func (n *DiscordNotifier) UpdateConfig(cfg DiscordConfig) {
	// M7: publish the whole state under stateMu.
	// L15: also invalidate when the recipient was CLEARED (or changed to an
	// empty value) — the old condition only fired for a non-empty new ID, so
	// clearing recipient_id left `ready` set and the cached channelID intact,
	// and messages kept going to the old DM.
	st := n.loadState()
	recipientChanged := cfg.RecipientID != st.config.RecipientID
	newChannel := st.channelID
	if recipientChanged {
		newChannel = ""
	}
	n.storeState(discordState{config: cfg, channelID: newChannel})
	if recipientChanged {
		atomic.StoreUint32(&n.ready, 0)
	}
}

// NotifyBatch sends a Discord message for new chapters. It mirrors Gotify's
// semantics: one notification per series per cooldown window, marking chapters
// as notified only on success.
func (n *DiscordNotifier) NotifyBatch(series, section string, chapters []string) bool {
	if !n.isReady() {
		if err := n.Start(); err != nil {
			log.Printf("[DISCORD] NotifyBatch start failed: %v", err)
			return false
		}
	}
	st := n.loadState() // M7: one snapshot per notification
	if !st.config.Enabled || st.config.BotToken == "" {
		log.Printf("[DISCORD] NotifyBatch skipped: enabled=%v, token=%v", st.config.Enabled, st.config.BotToken != "")
		return false
	}

	key := fmt.Sprintf("%s|%s", section, series)
	cooldownDur := time.Duration(st.config.CooldownSec) * time.Second
	if st.config.CooldownSec == 0 {
		cooldownDur = 3600 * time.Second
	}
	if last, ok := n.cooldown.Load(key); ok {
		entry := last.(cooldownEntry)
		if time.Since(entry.lastSent) < cooldownDur {
			debugLog("[DISCORD] Skipping batch notification for %s (cooldown)", series)
			return false
		}
	}

	if err := n.sendMessage(series, section, chapters); err != nil {
		log.Printf("[DISCORD] NotifyBatch failed for %s (%d chapters): %v — not marking as notified", series, len(chapters), err)
		return false
	}

	log.Printf("[DISCORD] Notification pushed for %s (%s): %d new chapter(s)", series, section, len(chapters))
	n.cooldown.Store(key, cooldownEntry{lastSent: time.Now()})
	n.tracker.Mark(section, series, chapters)
	return true
}

// NotifyArchiveBatch sends a Discord message for new archives added inside
// an h-manga artist directory. Mirrors NotifyBatch semantics but uses an
// archive-specific message containing the artist name and records via
// MarkArchive so it never collides with chapter tracking for the same
// artist. See GotifyNotifier.NotifyArchiveBatch for full context.
func (n *DiscordNotifier) NotifyArchiveBatch(artist, section string, archives []string) bool {
	if !n.isReady() {
		if err := n.Start(); err != nil {
			log.Printf("[DISCORD] NotifyArchiveBatch start failed: %v", err)
			return false
		}
	}
	st := n.loadState() // M7: one snapshot per notification
	if !st.config.Enabled || st.config.BotToken == "" {
		log.Printf("[DISCORD] NotifyArchiveBatch skipped: enabled=%v, token=%v", st.config.Enabled, st.config.BotToken != "")
		return false
	}
	if len(archives) == 0 {
		return false
	}

	key := fmt.Sprintf("%s|archive|%s", section, artist)
	cooldownDur := time.Duration(st.config.CooldownSec) * time.Second
	if st.config.CooldownSec == 0 {
		cooldownDur = 3600 * time.Second
	}
	if last, ok := n.cooldown.Load(key); ok {
		entry := last.(cooldownEntry)
		if time.Since(entry.lastSent) < cooldownDur {
			debugLog("[DISCORD] Skipping archive notification for %s (cooldown)", artist)
			return false
		}
	}

	if err := n.sendArchiveMessage(artist, section, archives); err != nil {
		log.Printf("[DISCORD] NotifyArchiveBatch failed for artist=%s (%d archives): %v — not marking as notified", artist, len(archives), err)
		return false
	}

	log.Printf("[DISCORD] Notification pushed for %s (%s): %d new archive(s)", artist, section, len(archives))
	n.cooldown.Store(key, cooldownEntry{lastSent: time.Now()})
	n.tracker.MarkArchive(section, artist, archives)
	return true
}

// SendTest sends a one-off test DM to verify the configuration.
func (n *DiscordNotifier) SendTest() error {
	if !n.loadState().config.Enabled { // M7
		return fmt.Errorf("discord not enabled")
	}
	if err := n.Start(); err != nil {
		return err
	}
	return n.sendRawMessage("Test notification", "Your Discord bot notifier is configured correctly.")
}

// createDMChannel calls POST /users/@me/channels and returns the channel ID.
func (n *DiscordNotifier) createDMChannel(recipientID string) (string, error) {
	body := map[string]string{"recipient_id": recipientID}
	var result struct {
		ID string `json:"id"`
	}
	if err := n.discordRequest("POST", "/users/@me/channels", body, &result); err != nil {
		return "", err
	}
	if result.ID == "" {
		return "", fmt.Errorf("discord did not return a channel ID")
	}
	return result.ID, nil
}

// sendMessage builds and sends a Discord embed for the new chapters.
func (n *DiscordNotifier) sendMessage(series, section string, chapters []string) error {
	title := fmt.Sprintf("New Chapter: %s", series)
	var description string
	if len(chapters) == 1 {
		description = fmt.Sprintf("Chapter %q has been added to %s", chapters[0], section)
	} else {
		description = fmt.Sprintf("%d new chapters have been added to %s", len(chapters), section)
	}

	embed := map[string]interface{}{
		"title":       title,
		"description": description,
		"color":       0x5865F2,
		"fields": []map[string]interface{}{
			{
				"name":  "Chapters",
				"value": strings.Join(chapters, "\n"),
			},
		},
	}
	payload := map[string]interface{}{"embeds": []interface{}{embed}}
	// M7: read the channel from a snapshot; never send to a stale/torn channel ID.
	st := n.loadState()
	if st.channelID == "" {
		return fmt.Errorf("discord DM channel not resolved")
	}
	return n.discordRequest("POST", "/channels/"+st.channelID+"/messages", payload, nil)
}

// sendArchiveMessage builds and sends a Discord embed for newly-detected
// archive files inside an h-manga artist directory. The message leads with
// the artist name and lists each archive filename under "Archives".
func (n *DiscordNotifier) sendArchiveMessage(artist, section string, archives []string) error {
	title := fmt.Sprintf("New Archive: %s", artist)
	var description string
	if len(archives) == 1 {
		description = fmt.Sprintf("Archive %q has been added to artist %q in %s", archives[0], artist, section)
	} else {
		description = fmt.Sprintf("%d new archives have been added to artist %q in %s", len(archives), artist, section)
	}

	embed := map[string]interface{}{
		"title":       title,
		"description": description,
		"color":       0x5865F2,
		"fields": []map[string]interface{}{
			{
				"name":  "Archives",
				"value": strings.Join(archives, "\n"),
			},
			{
				"name":  "Artist",
				"value": artist,
			},
		},
	}
	payload := map[string]interface{}{"embeds": []interface{}{embed}}
	// M7: read the channel from a snapshot; never send to a stale/torn channel ID.
	st := n.loadState()
	if st.channelID == "" {
		return fmt.Errorf("discord DM channel not resolved")
	}
	return n.discordRequest("POST", "/channels/"+st.channelID+"/messages", payload, nil)
}

// sendRawMessage sends a plain text message to the cached DM channel.
func (n *DiscordNotifier) sendRawMessage(title, message string) error {
	payload := map[string]interface{}{
		"content": fmt.Sprintf("**%s**\n%s", title, message),
	}
	// M7: read the channel from a snapshot; never send to a stale/torn channel ID.
	st := n.loadState()
	if st.channelID == "" {
		return fmt.Errorf("discord DM channel not resolved")
	}
	return n.discordRequest("POST", "/channels/"+st.channelID+"/messages", payload, nil)
}

// discordRequest executes a single Discord API request, honoring rate limits.
// It serializes the HTTP attempts themselves through sendMu so the bucket
// tracking logic doesn't race with itself — but ALL rate-limit sleeps happen
// with NO lock held. Sleeping under sendMu (429 Retry-After) or under rateMu
// (bucket-exhausted backoff) used to serialize every other send across
// scans and API handlers behind the wait, so one dead/rate-limited bucket
// could stall notification callers (including request handlers) for a minute
// or more.
func (n *DiscordNotifier) discordRequest(method, path string, body interface{}, result interface{}) error {
	url := discordAPIBase + path
	var bodyData []byte
	if body != nil {
		var err error
		bodyData, err = json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal request body: %w", err)
		}
	}

	// M7: read the token once so the first attempt and the 429 retry use the
	// same credentials rather than racing an admin config write.
	botToken := n.loadState().config.BotToken

	makeReq := func() (*http.Request, error) {
		var bodyReader io.Reader
		if len(bodyData) > 0 {
			bodyReader = bytes.NewReader(bodyData)
		}
		req, err := http.NewRequest(method, url, bodyReader)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bot "+botToken)
		if len(bodyData) > 0 {
			req.Header.Set("Content-Type", "application/json")
		}
		return req, nil
	}

	// attempt performs ONE HTTP exchange under sendMu (including bucket
	// bookkeeping, which is lock-cheap) and returns the status, the raw body,
	// and any wait the server asked us to honor. The wait is returned, never
	// slept on, so the caller can sleep with sendMu released.
	attempt := func() (status int, respBody []byte, sleep time.Duration, err error) {
		n.sendMu.Lock()
		defer n.sendMu.Unlock()

		req, err := makeReq()
		if err != nil {
			return 0, nil, 0, fmt.Errorf("create request: %w", err)
		}
		resp, err := n.client.Do(req)
		if err != nil {
			return 0, nil, 0, fmt.Errorf("request failed: %w", err)
		}
		defer resp.Body.Close()

		respBody, _ = io.ReadAll(resp.Body)
		status = resp.StatusCode

		// On 429, take Retry-After from the header or the JSON body.
		if status == http.StatusTooManyRequests {
			sleep = parseRetryAfter(resp.Header.Get("Retry-After"))
			var bodyRetry struct {
				RetryAfter float64 `json:"retry_after"`
			}
			if json.Unmarshal(respBody, &bodyRetry) == nil && bodyRetry.RetryAfter > 0 {
				sleep = time.Duration(bodyRetry.RetryAfter*1000) * time.Millisecond
			}
		}
		// Bucket-exhaustion bookkeeping (no sleep inside).
		if bucketSleep := n.updateRateLimit(resp.Header); bucketSleep > sleep {
			sleep = bucketSleep
		}
		return status, respBody, sleep, nil
	}

	status, respBody, sleep, err := attempt()
	if err != nil {
		return err
	}

	// On 429, honor the wait with sendMu released and retry once.
	if status == http.StatusTooManyRequests {
		if sleep <= 0 {
			sleep = time.Second
		}
		log.Printf("[DISCORD] Rate limited on %s, sleeping %v", path, sleep)
		time.Sleep(sleep)

		status, respBody, _, err = attempt()
		if err != nil {
			return fmt.Errorf("retry request failed: %w", err)
		}
	}

	if status >= 400 {
		return fmt.Errorf("discord %s %s returned %d: %s", method, path, status, string(respBody))
	}

	if result != nil && len(respBody) > 0 {
		if err := json.Unmarshal(respBody, result); err != nil {
			return fmt.Errorf("parse response: %w", err)
		}
	}
	return nil
}

// updateRateLimit parses X-RateLimit headers and records bucket reset times.
// If the bucket is exhausted it returns the delay the caller MUST sleep
// (with all notifier locks released); it never sleeps itself.
func (n *DiscordNotifier) updateRateLimit(header http.Header) time.Duration {
	bucketID := header.Get("X-RateLimit-Bucket")
	if bucketID == "" {
		return 0
	}

	resetAfter := parseRetryAfter(header.Get("X-RateLimit-Reset-After"))
	resetEpoch := int64(0)
	if v := header.Get("X-RateLimit-Reset"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			resetEpoch = int64(f)
		}
	}

	// If Remaining is 0, wait until the bucket resets.
	remaining := -1
	if v := header.Get("X-RateLimit-Remaining"); v != "" {
		remaining, _ = strconv.Atoi(v)
	}

	n.rateMu.Lock()

	bucket := n.rateBuckets[bucketID]
	if bucket == nil {
		bucket = &rateLimitBucket{}
		n.rateBuckets[bucketID] = bucket
	}

	var resetAt time.Time
	if resetAfter > 0 {
		resetAt = time.Now().Add(resetAfter)
	} else if resetEpoch > 0 {
		resetAt = time.Unix(resetEpoch, 0)
	}
	if !resetAt.IsZero() && resetAt.After(bucket.resetAt) {
		bucket.resetAt = resetAt
	}

	var delay time.Duration
	if remaining == 0 && !resetAt.IsZero() {
		if d := time.Until(resetAt); d > 0 {
			delay = d
		}
	}
	n.rateMu.Unlock()

	if delay > 0 {
		log.Printf("[DISCORD] Bucket %s exhausted, sleeping %v", bucketID, delay)
	}
	return delay
}

func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return time.Duration(f*1000) * time.Millisecond
	}
	return 0
}

// PushPendingNotifications sends notifications for all unnotified chapters
// (manga section) and unnotified archives (h-manga section). Returns the
// total number of batch notifications successfully sent across both kinds.
// See GotifyNotifier.PushPendingNotifications for full context.
func (n *DiscordNotifier) PushPendingNotifications(db *InMemoryDB, cfg *Config) int {
	sent := 0

	pending := n.tracker.GetPending(db)
	if len(pending) > 0 {
		grouped := make(map[string][]string)
		sectionForSeries := make(map[string]string)
		for _, nc := range pending {
			key := fmt.Sprintf("%s|%s", nc.Section, nc.Series)
			grouped[key] = append(grouped[key], nc.Chapter)
			sectionForSeries[key] = nc.Section
		}

		failed := 0
		for key, chapters := range grouped {
			section := sectionForSeries[key]
			parts := strings.SplitN(key, "|", 2)
			series := ""
			if len(parts) == 2 {
				series = parts[1]
			}
			if n.NotifyBatch(series, section, chapters) {
				sent++
			} else {
				failed++
				log.Printf("[DISCORD] PushPendingNotifications: failed to send for series=%s section=%s (%d chapters)", series, section, len(chapters))
			}
		}
		if failed > 0 {
			log.Printf("[DISCORD] PushPendingNotifications: chapters: %d succeeded, %d failed", sent, failed)
		}
	}

	if cfg != nil {
		hMangaDir := cfg.Directories[SectionHManga]
		if hMangaDir != "" {
			archivePending := n.tracker.GetPendingArchives(hMangaDir)
			if len(archivePending) > 0 {
				grouped := make(map[string][]string)
				sectionForArtist := make(map[string]string)
				for _, na := range archivePending {
					key := na.Artist
					grouped[key] = append(grouped[key], na.Archive)
					sectionForArtist[key] = na.Section
				}
				failed := 0
				for artist, archives := range grouped {
					section := sectionForArtist[artist]
					if n.NotifyArchiveBatch(artist, section, archives) {
						sent++
					} else {
						failed++
						log.Printf("[DISCORD] PushPendingNotifications: failed to send for artist=%s section=%s (%d archives)", artist, section, len(archives))
					}
				}
				if failed > 0 {
					log.Printf("[DISCORD] PushPendingNotifications: archives: %d succeeded, %d failed", sent, failed)
				}
			}
		}
	}

	return sent
}
