// Authentication: encrypted local user store, argon2id password hashing,
// HMAC-signed stateless session cookies, and route gating middleware.
package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/argon2"
)

// AuthConfig mirrors the "auth" block in config.json.
type AuthConfig struct {
	Enabled           bool   `json:"enabled"`
	AllowRegistration bool   `json:"allow_registration"`
	AdminListenAddr   string `json:"admin_listen_addr"`
}

// userRecord is one entry in the encrypted users store.
type userRecord struct {
	Username   string `json:"username"`
	Argon2Hash string `json:"argon2Hash"`
	Role       string `json:"role"` // "admin" | "user"
	Created    int64  `json:"created"`
}

// users.json on disk is `{"secret": <32B>, "nonce": <12B>, "data": <GCM ciphertext of users map>}`.

const (
	sessionCookieName = "mv_session"
	sessionTTL        = 30 * 24 * time.Hour
	sessionRefreshWin = 7 * 24 * time.Hour
)

// authStore is the encrypted users.json store plus the shared secret used
// for both store encryption (AES-256-GCM key) and session HMAC signing.
type authStore struct {
	path   string
	secret []byte // 32 random bytes, persisted inside the encrypted file
	users  map[string]*userRecord
	mu     sync.RWMutex
}

// newAuthStore resolves the users.json location: MV_USERS_DIR env override
// first, else next to the config file (desktop convention). In containers
// the config lives on the container layer (/app/config.json), whose
// directory is NOT writable by the runtime user and NOT covered by the
// data volume — so deployments MUST set MV_USERS_DIR to a volume path
// (compose sets MV_USERS_DIR=/app/data). Otherwise auth fails closed.
func newAuthStore(configDir string) (*authStore, error) {
	storeDir := os.Getenv("MV_USERS_DIR")
	if storeDir != "" {
		log.Printf("[AUTH] users.json directory from MV_USERS_DIR: %s", storeDir)
	} else {
		storeDir = configDir
	}
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating users dir %s: %w", storeDir, err)
	}
	s := &authStore{path: filepath.Join(storeDir, "users.json")}

	if data, err := os.ReadFile(s.path); err == nil {
		if err := s.load(data); err != nil {
			return nil, fmt.Errorf("loading users store: %w", err)
		}
		return s, nil
	} else if !os.IsNotExist(err) {
		// M3: a store that exists but can't be READ is an operational
		// failure — refuse to continue with auth silently disabled.
		return nil, fmt.Errorf("reading users store: %w", err)
	}

	// First run: generate secret and start with an empty store.
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	s.secret = secret
	s.users = make(map[string]*userRecord)
	if err := s.persist(); err != nil {
		return nil, err
	}
	log.Printf("[AUTH] Created encrypted user store at %s", s.path)
	return s, nil
}

// load decrypts users.json, generating/repairing the secret from its header.
func (s *authStore) load(data []byte) error {
	var blob struct {
		Secret []byte `json:"secret"`
		Nonce  []byte `json:"nonce"`
		Data   []byte `json:"data"`
	}
	if err := json.Unmarshal(data, &blob); err != nil || len(blob.Secret) != 32 {
		return fmt.Errorf("malformed users store")
	}
	s.secret = blob.Secret
	plaintext, err := decryptUsers(blob.Secret, blob.Nonce, blob.Data)
	if err != nil {
		return fmt.Errorf("decrypting users store: %w", err)
	}
	s.users = make(map[string]*userRecord)
	if len(plaintext) > 0 {
		if err := json.Unmarshal(plaintext, &s.users); err != nil {
			return fmt.Errorf("parsing users: %w", err)
		}
	}
	return nil
}

// persist AES-256-GCM encrypts the user map and rewrites users.json.
func (s *authStore) persist() error {
	plaintext, err := json.Marshal(s.users)
	if err != nil {
		return err
	}
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	data := encryptUsers(s.secret, nonce, plaintext)
	blob, err := json.Marshal(map[string][]byte{"secret": s.secret, "nonce": nonce, "data": data})
	if err != nil {
		return err
	}
	return atomicWriteFile(s.path, blob, 0600)
}

func encryptUsers(secret, nonce, plaintext []byte) []byte {
	block, _ := aes.NewCipher(secret) // 32 bytes = AES-256
	gcm, _ := cipher.NewGCM(block)
	return gcm.Seal(nil, nonce, plaintext, nil)
}

func decryptUsers(secret, nonce, data []byte) ([]byte, error) {
	block, err := aes.NewCipher(secret)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, nonce, data, nil)
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// hashPassword derives an argon2id hash (time=1, memory=64MB, threads=4).
func hashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("salt generation: %w", err)
	}
	h := argon2.IDKey([]byte(password), salt, 1, 64*1024, 4, 32)
	return fmt.Sprintf("argon2id$%s$%s", base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(h)), nil
}

// verifyPassword checks a password against a stored argon2id hash of the
// form "argon2id$<salt>$<hash>". Unknown-user logins pass the startup-derived
// dummyHash (see setupAuthRoutes) so every login costs exactly one 64MB
// argon2id derivation regardless of whether the username exists.
func verifyPassword(password, stored string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 3 || parts[0] != "argon2id" {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[1])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[2])
	if err1 != nil || err2 != nil {
		return false
	}
	h := argon2.IDKey([]byte(password), salt, 1, 64*1024, 4, uint32(len(want)))
	return subtle.ConstantTimeCompare(h, want) == 1
}

// ============================================================
// Sessions: HMAC-signed stateless cookie
// ============================================================

func sessionKey(secret []byte) []byte {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("session|"))
	return mac.Sum(nil)
}

func signSession(key []byte, payload []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// issueSession builds the cookie value "<b64 payload>.<b64 hmac>".
func issueSession(key []byte, username string, exp time.Time) string {
	payload, _ := json.Marshal(struct {
		U string `json:"u"`
		E int64  `json:"e"`
	}{username, exp.Unix()})
	p := base64.RawURLEncoding.EncodeToString(payload)
	return p + "." + signSession(key, []byte(p))
}

// sessionRejectReason classifies WHY a session cookie failed validation.
// Used by the gate middleware for diagnosable logs: "no-cookie" (client
// never had / lost the session — cookie blocking, cleared storage),
// "bad-signature" (cookie present but auth_secret rotated or cookie from a
// different deployment), "expired", "malformed".
func sessionRejectReason(key []byte, cookie string) string {
	dot := strings.LastIndex(cookie, ".")
	if dot < 0 {
		return "malformed"
	}
	payloadB64, sig := cookie[:dot], cookie[dot+1:]
	wantSig := signSession(key, []byte(payloadB64))
	want, err1 := base64.RawURLEncoding.DecodeString(wantSig)
	got, err2 := base64.RawURLEncoding.DecodeString(sig)
	if err1 != nil || err2 != nil || subtle.ConstantTimeCompare(want, got) != 1 {
		return "bad-signature"
	}
	payload, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return "malformed"
	}
	var s struct {
		U string `json:"u"`
		E int64  `json:"e"`
	}
	if err := json.Unmarshal(payload, &s); err != nil || s.U == "" {
		return "malformed"
	}
	if time.Now().After(time.Unix(s.E, 0)) {
		return "expired"
	}
	return "valid"
}

// parseSession validates the cookie and returns the username + expiry.
func parseSession(key []byte, cookie string) (string, time.Time, bool) {
	if sessionRejectReason(key, cookie) != "valid" {
		return "", time.Time{}, false
	}
	dot := strings.LastIndex(cookie, ".")
	payloadB64, _ := cookie[:dot], cookie[dot+1:]
	payload, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return "", time.Time{}, false
	}
	var s struct {
		U string `json:"u"`
		E int64  `json:"e"`
	}
	if err := json.Unmarshal(payload, &s); err != nil || s.U == "" {
		return "", time.Time{}, false
	}
	exp := time.Unix(s.E, 0)
	return s.U, exp, true
}

func setSessionCookie(c *gin.Context, secret []byte, username string, exp time.Time) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     sessionCookieName,
		Value:    issueSession(sessionKey(secret), username, exp),
		Path:     "/",
		MaxAge:   int(time.Until(exp).Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

func clearSessionCookie(c *gin.Context) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

// currentUser returns the signed-in username and expiry, or empty string.
func currentUser(c *gin.Context, secret []byte) (string, time.Time) {
	ck, err := c.Request.Cookie(sessionCookieName)
	if err != nil {
		return "", time.Time{}
	}
	user, exp, ok := parseSession(sessionKey(secret), ck.Value)
	if !ok {
		return "", time.Time{}
	}
	// Sliding refresh: re-issue when within 7 days of expiry.
	if time.Until(exp) < sessionRefreshWin {
		setSessionCookie(c, secret, user, time.Now().Add(sessionTTL))
	}
	return user, exp
}

// ============================================================
// Middleware
// ============================================================

// requireAuth rejects requests without a valid session. Gated responses are
// marked Cache-Control: private so shared HTTP caches never store them.
func requireAuth(store *authStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		user, _ := currentUser(c, store.secret)
		if user == "" {
			logSessionReject(c, store.secret, "requireAuth")
			c.Header("Cache-Control", "no-store")
			c.AbortWithStatusJSON(401, gin.H{"error": "Authentication required"})
			return
		}
		c.Set("username", user)
		c.Next()
	}
}

// logSessionReject writes one diagnosable line for an auth rejection:
// which gate, the path, and WHY the session failed (no-cookie vs
// bad-signature vs expired). Always logged (not debug-gated): rejections
// are rare, and this is the primary diagnostic for "logged out on close"
// mobile reports.
func logSessionReject(c *gin.Context, secret []byte, gate string) {
	reason := "no-cookie"
	if ck, err := c.Request.Cookie(sessionCookieName); err == nil {
		reason = sessionRejectReason(sessionKey(secret), ck.Value)
	}
	log.Printf("[AUTH] 401 gate=%s path=%s reason=%s ip=%s", gate, c.Request.URL.Path, reason, c.ClientIP())
}

// loginLimiter is a small sliding-window rate limiter for /api/auth/login
// (M2): 10 failed logins per source IP within a 5-minute window. Each
// attempt costs a 64MB argon2id derivation, so without this an
// unauthenticated attacker could force large concurrent memory allocations.
// Sized for a handful of concurrent clients; map entries are pruned on each
// check, so stale IPs' entries are freed lazily.
var loginLimiter = struct {
	sync.Mutex
	failed map[string][]time.Time // source IP -> failure timestamps
}{failed: make(map[string][]time.Time)}

// loginFailed records a failure for src and reports whether further attempts
// are permitted (max 10 failures within 5 minutes). Callers verify the
// password FIRST, then call this on the failure path, then respond 429 when
// it returns false — the failure is still recorded on the request that hits
// the limit.
func loginFailed(src string) bool {
	loginLimiter.Lock()
	defer loginLimiter.Unlock()
	now := time.Now()
	cutoff := now.Add(-5 * time.Minute)
	kept := loginLimiter.failed[src][:0]
	for _, t := range loginLimiter.failed[src] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	loginLimiter.failed[src] = append(kept, now)
	return len(loginLimiter.failed[src]) > 10
}

// requireAdmin requires an admin-role session.
func requireAdmin(store *authStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		user, _ := currentUser(c, store.secret)
		if user == "" {
			c.Header("Cache-Control", "no-store")
			c.AbortWithStatusJSON(401, gin.H{"error": "Authentication required"})
			return
		}
		store.mu.RLock()
		rec := store.users[strings.ToLower(user)]
		role := ""
		if rec != nil {
			role = rec.Role
		}
		store.mu.RUnlock()
		if role != "admin" {
			c.Header("Cache-Control", "private")
			c.AbortWithStatusJSON(403, gin.H{"error": "Admin role required"})
			return
		}
		c.Set("username", user)
		c.Next()
	}
}

// isRFC1918 reports whether the request source IP is private.
func isRFC1918(ip net.IP) bool {
	return ip != nil && (ip.IsPrivate() || ip.IsLoopback())
}

// requireLAN allows only authenticated admins connecting from RFC1918 sources.
func requireLAN(store *authStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		src, _, err := net.SplitHostPort(c.Request.RemoteAddr)
		if err != nil {
			src = c.Request.RemoteAddr
		}
		ip := net.ParseIP(src)
		if ip == nil || !isRFC1918(ip) {
			c.Header("Cache-Control", "no-store")
			c.AbortWithStatusJSON(403, gin.H{"error": "Admin API is local-network only"})
			return
		}
		requireAdmin(store)(c)
	}
}

// sectionGate gates media/thumbnail reads per section: manga is public,
// everything else (including an empty/missing section param, which the
// handlers default to the images section server-side) requires auth.
func sectionGate(store *authStore, enabled bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !enabled {
			c.Next()
			return
		}
		if c.Query("section") == SectionManga {
			c.Next()
			return
		}
		if user, _ := currentUser(c, store.secret); user != "" {
			c.Header("Cache-Control", "private")
			c.Next()
			return
		}
		logSessionReject(c, store.secret, "mediaGate")
		c.Header("Cache-Control", "no-store")
		c.AbortWithStatusJSON(401, gin.H{"error": "Authentication required"})
	}
}

// authContext bundles the active auth state for route wiring in main().
type authContext struct {
	store   *authStore
	enabled bool
}

// mediaCacheControl returns the Cache-Control header for /api/media and
// /api/thumbnail responses. With auth disabled these are public media; with
// auth enabled only manga is public, so gated content must be marked private
// so shared HTTP caches never store authenticated responses.
//
// NOT immutable: media URLs are mutable relative paths and clients only
// learn the mtime (?v= stamp) after a first response carrying X-File-Mtime,
// so an unversioned URL cached here would hide an in-place edit for the
// full max-age window (see mediaCacheControlPublic's doc). The thumbnail
// cache-hit branch may add `immutable` itself because those URLs are always
// ?v=-stamped by the client.
func (a *authContext) mediaCacheControl(section string) string {
	if a.enabled && section != SectionManga {
		return "private, max-age=604800"
	}
	return mediaCacheControlPublic
}

// mediaGate gates media/thumbnail reads: manga section stays public,
// images/h-manga require a session when auth is enabled.
func (a *authContext) mediaGate() gin.HandlerFunc {
	return sectionGate(a.store, a.enabled)
}

// readGate protects read endpoints (files/folders/tags read/series-info) —
// public for manga section reads, auth for the rest.
func (a *authContext) readGate() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !a.enabled {
			c.Next()
			return
		}
		section := c.Query("section")
		if section == SectionManga {
			c.Next()
			return
		}
		if section == "" {
			// Ambiguous scope — require auth (tags, series-info without an
			// explicit manga section are treated as gated).
			if user, _ := currentUser(c, a.store.secret); user != "" {
				c.Header("Cache-Control", "private")
				c.Next()
				return
			}
			logSessionReject(c, a.store.secret, "readGate")
			c.Header("Cache-Control", "no-store")
			c.AbortWithStatusJSON(401, gin.H{"error": "Authentication required"})
			return
		}
		// Non-manga section read.
		if user, _ := currentUser(c, a.store.secret); user != "" {
			c.Header("Cache-Control", "private")
			c.Next()
			return
		}
		logSessionReject(c, a.store.secret, "readGate")
		c.Header("Cache-Control", "no-store")
		c.AbortWithStatusJSON(401, gin.H{"error": "Authentication required"})
	}
}

// mutateGate protects everything non-public: tag mutation, logs, metrics,
// scan/reindex triggers (401 anonymous, 403 non-admin when auth enabled).
func (a *authContext) adminGate() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !a.enabled {
			c.Next()
			return
		}
		user, _ := currentUser(c, a.store.secret)
		if user == "" {
			logSessionReject(c, a.store.secret, "adminGate")
			c.Header("Cache-Control", "no-store")
			c.AbortWithStatusJSON(401, gin.H{"error": "Authentication required"})
			return
		}
		a.store.mu.RLock()
		rec := a.store.users[strings.ToLower(user)]
		role := ""
		if rec != nil {
			role = rec.Role
		}
		a.store.mu.RUnlock()
		if role != "admin" {
			c.Header("Cache-Control", "private")
			c.AbortWithStatusJSON(403, gin.H{"error": "Admin role required"})
			return
		}
		c.Set("username", user)
		c.Next()
	}
}

// userGate requires any signed-in user (401 when anonymous).
func (a *authContext) userGate() gin.HandlerFunc {
	return func(c *gin.Context) {
		// Disabled semantics must match readGate/adminGate/mediaGate: auth
		// disabled means NO route-level auth. Without this check the bare
		// requireAuth 401'd every userGate endpoint (thumbnails status +
		// orphans, tags list, gotify/discord pending) even with
		// auth.enabled false, breaking the documented "disabled = public"
		// contract and the admin pages in default deployments.
		if !a.enabled {
			c.Next()
			return
		}
		requireAuth(a.store)(c)
	}
}

// setupAuthRoutes registers /api/auth/* endpoints and initializes the user
// store. Returns an authContext used to gate other routes.
//
// M3: when the store is unavailable, the server refuses to start rather than
// silently disabling auth while config.json says auth.enabled: true — a
// corrupt/unreadable store must never fail open to a public server.
func setupAuthRoutes(api gin.IRouter, cfg *Config) *authContext {
	store, err := newAuthStore(filepath.Dir(configFilePath))
	if err != nil {
		log.Printf("[AUTH] FATAL: auth.enabled is true but the user store is unusable: %v", err)
		log.Printf("[AUTH] Refusing to start with auth configured but unavailable (fail-closed). Delete users.json to re-bootstrap, or set auth.enabled=false.")
		msg := fmt.Sprintf("Authentication is enabled but users.json is unusable:\n%v\n\n"+
			"Set MV_USERS_DIR to a writable, persistent directory (containers: /app/data), "+
			"or delete users.json to recreate it (all users are lost), or set \"auth.enabled\": false in config.json.", err)
		showFatalError(msg)
		os.Exit(1)
	}
	enabled := cfg.Auth.Enabled
	log.Printf("[AUTH] Authentication %v", map[bool]string{true: "ENABLED — manga public, other sections gated", false: "disabled — all sections public"}[enabled])

	// M2: one dummy hash derived at startup — unknown-user logins verify
	// against it so every login costs exactly one 64MB argon2 derivation.
	// A startup-fresh salt is safe here: the hash is only ever compared
	// (never matched), and reusing it across requests keeps login cost
	// constant without letting an attacker mint new allocations per request.
	dummyHash, err := hashPassword("timing-equalizer")
	if err != nil {
		log.Printf("[AUTH] FATAL: could not derive login timing equalizer: %v", err)
		showFatalError("Password hash initialization failed: " + err.Error())
		os.Exit(1)
	}

	// Registration: the FIRST call bootstraps an admin; subsequent calls need
	// an admin session (and respect auth.allow_registration).
	api.POST("/auth/register", func(c *gin.Context) {
		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || req.Username == "" || req.Password == "" {
			c.JSON(400, gin.H{"error": "username and password are required"})
			return
		}
		username := strings.ToLower(strings.TrimSpace(req.Username))
		if username == "" || len(req.Password) < 8 {
			c.JSON(400, gin.H{"error": "password must be at least 8 characters"})
			return
		}

		// Fast rejection path WITHOUT holding the write lock (avoids the
		// Lock→RUnlock mismatch that crashed the server on the second
		// registration). `first` is re-derived under the write lock below
		// (M5) — this pre-check is advisory only.
		adminConfirmed := false
		store.mu.RLock()
		first := len(store.users) == 0
		if !first {
			user, _ := currentUser(c, store.secret)
			rec := store.users[strings.ToLower(user)]
			if user == "" {
				store.mu.RUnlock()
				c.Header("Cache-Control", "no-store")
				c.JSON(401, gin.H{"error": "Authentication required"})
				return
			}
			if rec != nil && rec.Role == "admin" {
				adminConfirmed = true
			}
		}
		store.mu.RUnlock()

		if !first {
			if !adminConfirmed {
				c.Header("Cache-Control", "private")
				c.JSON(403, gin.H{"error": "Admin role required"})
				return
			}
			if !cfg.Auth.AllowRegistration {
				c.Header("Cache-Control", "private")
				c.JSON(403, gin.H{"error": "Registration is disabled"})
				return
			}
		}

		// M5: the write-locked section re-derives `first` — two concurrent
		// registrations must not both observe an empty store and become
		// admin. The pre-lock check above is just a fast rejection path.
		store.mu.Lock()
		first = len(store.users) == 0
		role := "user"
		if first {
			role = "admin"
		}
		if _, exists := store.users[username]; exists {
			store.mu.Unlock()
			c.JSON(409, gin.H{"error": "Username already taken"})
			return
		}
		pwHash, hashErr := hashPassword(req.Password)
		if hashErr != nil {
			store.mu.Unlock()
			c.JSON(500, gin.H{"error": "Failed to hash password"})
			return
		}
		store.users[username] = &userRecord{
			Username:   username,
			Argon2Hash: pwHash,
			Role:       role,
			Created:    time.Now().Unix(),
		}
		err := store.persist()
		store.mu.Unlock()
		if err != nil {
			c.JSON(500, gin.H{"error": "Failed to persist user store"})
			return
		}
		log.Printf("[AUTH] Registered user %q (role=%s) from %s", username, role, c.ClientIP())
		c.JSON(201, gin.H{"username": username, "role": role})
	})

	api.POST("/auth/login", func(c *gin.Context) {
		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || req.Username == "" {
			c.JSON(400, gin.H{"error": "Invalid request"})
			return
		}
		username := strings.ToLower(strings.TrimSpace(req.Username))
		store.mu.RLock()
		rec := store.users[username]
		stored := dummyHash // timing equalizer for unknown users (M2)
		if rec != nil {
			stored = rec.Argon2Hash
		}
		store.mu.RUnlock()
		if !verifyPassword(req.Password, stored) {
			// M2: rate-limit failed logins per source IP.
			if loginFailed(c.ClientIP()) {
				log.Printf("[AUTH] Login rate-limited for %q from %s", username, c.ClientIP())
				c.Header("Retry-After", "60")
				c.JSON(429, gin.H{"error": "Too many failed attempts — try again later"})
				return
			}
			log.Printf("[AUTH] Failed login for %q from %s", username, c.ClientIP())
			c.JSON(401, gin.H{"error": "Invalid username or password"})
			return
		}
		exp := time.Now().Add(sessionTTL)
		setSessionCookie(c, store.secret, username, exp)
		log.Printf("[AUTH] Login: %s from %s", username, c.ClientIP())
		c.JSON(200, gin.H{"username": username})
	})

	api.POST("/auth/logout", func(c *gin.Context) {
		clearSessionCookie(c)
		c.JSON(200, gin.H{"success": true})
	})

	api.GET("/auth/me", func(c *gin.Context) {
		user, _ := currentUser(c, store.secret)
		if user == "" {
			c.Header("Cache-Control", "no-store")
			c.JSON(401, gin.H{"error": "Not signed in"})
			return
		}
		store.mu.RLock()
		role := ""
		if rec := store.users[strings.ToLower(user)]; rec != nil {
			role = rec.Role
		}
		store.mu.RUnlock()
		c.Header("Cache-Control", "private")
		c.JSON(200, gin.H{"username": user, "role": role})
	})

	api.POST("/auth/change-password", func(c *gin.Context) {
		user, _ := currentUser(c, store.secret)
		if user == "" {
			c.Header("Cache-Control", "no-store")
			c.JSON(401, gin.H{"error": "Authentication required"})
			return
		}
		var req struct {
			Old  string `json:"old"`
			Next string `json:"next"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || len(req.Next) < 8 {
			c.JSON(400, gin.H{"error": "next password must be at least 8 characters"})
			return
		}
		store.mu.Lock()
		rec := store.users[strings.ToLower(user)]
		if rec == nil {
			store.mu.Unlock()
			c.JSON(401, gin.H{"error": "Unknown user"})
			return
		}
		if !verifyPassword(req.Old, rec.Argon2Hash) {
			store.mu.Unlock()
			c.JSON(403, gin.H{"error": "Current password is incorrect"})
			return
		}
		nextHash, hashErr := hashPassword(req.Next)
		if hashErr != nil {
			store.mu.Unlock()
			c.JSON(500, gin.H{"error": "Failed to hash password"})
			return
		}
		rec.Argon2Hash = nextHash
		err := store.persist()
		store.mu.Unlock()
		if err != nil {
			c.JSON(500, gin.H{"error": "Failed to persist password change"})
			return
		}
		c.JSON(200, gin.H{"success": true})
	})

	return &authContext{store: store, enabled: enabled}
}

// startAdminAPI starts the LAN-only admin API listener (auth + RFC1918
// source-IP middleware). No-op when auth is disabled.
func startAdminAPI(cfg *Config, store *authStore) {
	if !cfg.Auth.Enabled {
		return
	}
	addr := cfg.Auth.AdminListenAddr
	if addr == "" {
		addr = ":3001"
	}
	ar := gin.New()
	ar.Use(gin.Recovery())
	admin := ar.Group("/api/admin/users")
	admin.Use(requireLAN(store))
	admin.GET("", func(c *gin.Context) {
		store.mu.RLock()
		out := make([]gin.H, 0, len(store.users))
		for _, u := range store.users {
			out = append(out, gin.H{"username": u.Username, "role": u.Role, "created": u.Created})
		}
		store.mu.RUnlock()
		sort.Slice(out, func(i, j int) bool { return out[i]["username"].(string) < out[j]["username"].(string) })
		c.JSON(200, out)
	})
	admin.POST("", func(c *gin.Context) {
		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
			Role     string `json:"role"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || req.Username == "" || req.Password == "" {
			c.JSON(400, gin.H{"error": "username and password are required"})
			return
		}
		if req.Role != "admin" && req.Role != "user" {
			c.JSON(400, gin.H{"error": "role must be admin or user"})
			return
		}
		username := strings.ToLower(strings.TrimSpace(req.Username))
		store.mu.Lock()
		if _, exists := store.users[username]; exists {
			store.mu.Unlock()
			c.JSON(409, gin.H{"error": "Username already taken"})
			return
		}
		pwHash, hashErr := hashPassword(req.Password)
		if hashErr != nil {
			store.mu.Unlock()
			c.JSON(500, gin.H{"error": "Failed to hash password"})
			return
		}
		store.users[username] = &userRecord{
			Username:   username,
			Argon2Hash: pwHash,
			Role:       req.Role,
			Created:    time.Now().Unix(),
		}
		err := store.persist()
		store.mu.Unlock()
		if err != nil {
			c.JSON(500, gin.H{"error": "Failed to persist user store"})
			return
		}
		log.Printf("[AUTH] Admin added user %q (role=%s)", username, req.Role)
		c.JSON(201, gin.H{"username": username, "role": req.Role})
	})
	admin.DELETE("/:username", func(c *gin.Context) {
		username := strings.ToLower(c.Param("username"))
		store.mu.Lock()
		_, exists := store.users[username]
		if exists && len(store.users) == 1 {
			store.mu.Unlock()
			c.JSON(400, gin.H{"error": "Cannot remove the last user"})
			return
		}
		if exists {
			delete(store.users, username)
		}
		err := store.persist()
		store.mu.Unlock()
		if !exists {
			c.JSON(404, gin.H{"error": "Unknown user"})
			return
		}
		if err != nil {
			c.JSON(500, gin.H{"error": "Failed to persist user store"})
			return
		}
		log.Printf("[AUTH] Admin removed user %q", username)
		c.JSON(200, gin.H{"success": true})
	})

	go func() {
		srv := &http.Server{Addr: addr, Handler: ar, ReadTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
		log.Printf("[AUTH] Admin API listening on %s (LAN-only)", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("[AUTH] Admin API listener stopped: %v", err)
		}
	}()
}