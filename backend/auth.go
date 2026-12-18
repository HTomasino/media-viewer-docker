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
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/argon2"
)

// AuthConfig mirrors the "auth" block in config.json.
type AuthConfig struct {
	Enabled           bool   `json:"enabled"`
	AllowRegistration bool   `json:"allow_registration"`
	AdminListenAddr   string `json:"admin_listen_addr"`
	// SecureCookies marks the session cookie Secure (L12). Leave false on
	// plain-HTTP LAN deployments (the cookie would never be sent); set true
	// when the server or a reverse proxy terminates TLS.
	SecureCookies bool `json:"secure_cookies"`
}

// userRecord is one entry in the encrypted users store.
type userRecord struct {
	Username   string `json:"username"`
	Argon2Hash string `json:"argon2Hash"`
	Role       string `json:"role"` // "admin" | "user"
	Created    int64  `json:"created"`
	// PwVersion bumps on every successful password change (S-5). Session
	// cookies carry it, so changing a password revokes every OTHER device's
	// cookie on its next request (the acting device gets a re-issued one).
	// Records written before this field existed unmarshal as 0, and cookies
	// issued before the field existed also decode as 0 — so shipping this
	// change logs nobody out; only a real password change does.
	PwVersion int `json:"pwVersion"`
}

// users.json on disk has one of two shapes:
//
//	legacy     {"secret": <32B>, "nonce": <12B>, "data": <GCM ciphertext>}
//	external   {"kdf": "env", "salt": <16B>, "nonce": <12B>, "data": <GCM ciphertext>}
//
// H8: the legacy shape stores the AES key in the same file as the ciphertext it
// protects, so the "encrypted store" provided zero confidentiality — anyone who
// could read users.json recovered every argon2 hash (and could then crack them
// offline) and could also forge session cookies, since the HMAC key is the same
// secret. A self-contained file on one host cannot be a confidentiality
// boundary, so the honest fix moves the key OUT of the file: set
// MV_STORE_SECRET (or MV_STORE_SECRET_FILE pointing at a file, e.g. a Docker
// secret) and the store key is derived from that value plus a per-file salt and
// is never written to disk. Without the env var the legacy behaviour is kept so
// existing installs continue to work — it is obfuscation only, and the startup
// log now says so instead of claiming "encrypted".
const (
	envStoreSecret     = "MV_STORE_SECRET"
	envStoreSecretFile = "MV_STORE_SECRET_FILE"
	storeKDFEnv        = "env"
	storeSaltSize      = 16
)

// storeSecretFromEnv returns the externally supplied store secret, or nil when
// none is configured (legacy mode). MV_STORE_SECRET_FILE wins so a mounted
// secret file can be used instead of putting the value in the environment.
func storeSecretFromEnv() ([]byte, error) {
	if p := os.Getenv(envStoreSecretFile); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", envStoreSecretFile, err)
		}
		return []byte(strings.TrimRight(string(b), "\r\n")), nil
	}
	if v := os.Getenv(envStoreSecret); v != "" {
		return []byte(v), nil
	}
	return nil, nil
}

// deriveStoreKey turns the external secret + per-file salt into the 32-byte
// store key. The salt is not secret (it lives in the file); it binds the key to
// this particular store and keeps two installs sharing one secret from producing
// identical ciphertexts.
func deriveStoreKey(storeSecret, salt []byte) []byte {
	h := sha256.New()
	h.Write([]byte("media-viewer-store-v1|"))
	h.Write(storeSecret)
	h.Write([]byte("|"))
	h.Write(salt)
	return h.Sum(nil)
}

const (
	sessionCookieName = "mv_session"
	sessionTTL        = 30 * 24 * time.Hour
	sessionRefreshWin = 7 * 24 * time.Hour
)

// authStore is the encrypted users.json store plus the shared secret used
// for both store encryption (AES-256-GCM key) and session HMAC signing.
type authStore struct {
	path   string
	secret []byte // 32-byte store key: read from the file (legacy) or derived (external)
	// salt is the KDF salt for external-key mode; nil in legacy mode.
	salt []byte
	// external is true when the store key comes from MV_STORE_SECRET[_FILE]
	// rather than from the file itself, and controls the shape persist() writes.
	external bool
	// needsRewrite is set when an inline-key file was loaded while an external
	// secret is configured: the next persist converts the file to external-key
	// form (H8 migration), after newAuthStore backs the original up.
	needsRewrite bool
	users        map[string]*userRecord
	mu           sync.RWMutex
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

	// H8: decide up front whether the store key lives outside the file.
	extSecret, err := storeSecretFromEnv()
	if err != nil {
		return nil, err
	}
	s.external = len(extSecret) > 0
	if s.external {
		log.Printf("[AUTH] Store key from %s/%s (users.json will NOT contain the key)", envStoreSecretFile, envStoreSecret)
	}

	if data, err := os.ReadFile(s.path); err == nil {
		if err := s.load(data, extSecret); err != nil {
			return nil, fmt.Errorf("loading users store: %w", err)
		}
		if s.needsRewrite {
			// Back the inline-key file up before converting it: with an
			// external key in place, a later removal of MV_STORE_SECRET can no
			// longer decrypt the converted file (it fails closed), so the
			// original is the only way back.
			backup := s.path + ".pre-external-key"
			if err := os.WriteFile(backup, data, 0600); err != nil {
				log.Printf("[AUTH] WARNING: could not back up users.json to %s before migrating to external-key form: %v", backup, err)
			}
			if err := s.persist(); err != nil {
				return nil, fmt.Errorf("migrating users store to external key: %w", err)
			}
			s.needsRewrite = false
			log.Printf("[AUTH] Migrated users store to external-key form (key no longer stored in %s); signed-out sessions must re-login. Pre-migration copy: %s", s.path, backup)
		}
		return s, nil
	} else if !os.IsNotExist(err) {
		// M3: a store that exists but can't be READ is an operational
		// failure — refuse to continue with auth silently disabled.
		return nil, fmt.Errorf("reading users store: %w", err)
	}

	// First run: build the store key and start with an empty store.
	if s.external {
		s.salt = make([]byte, storeSaltSize)
		if _, err := rand.Read(s.salt); err != nil {
			return nil, err
		}
		s.secret = deriveStoreKey(extSecret, s.salt)
	} else {
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return nil, err
		}
		s.secret = secret
		// H8: say what this mode actually is. The key sits next to the
		// ciphertext, so this protects against casual file browsing, not
		// against anyone who can read users.json.
		log.Printf("[AUTH] WARNING: no %s configured — the user-store key is stored inside %s, so the encryption is obfuscation only. Set %s (or %s) to keep the key out of the file.", envStoreSecret, s.path, envStoreSecret, envStoreSecretFile)
	}
	s.users = make(map[string]*userRecord)
	if err := s.persist(); err != nil {
		return nil, err
	}
	log.Printf("[AUTH] Created user store at %s", s.path)
	return s, nil
}

// gcmNonceSize is AES-GCM's fixed nonce size. Validated on load (M9).
const gcmNonceSize = 12

// load decrypts users.json and establishes the store key. extSecret is the
// externally supplied key material (nil when none is configured).
func (s *authStore) load(data []byte, extSecret []byte) error {
	var blob struct {
		KDF    string `json:"kdf"`
		Salt   []byte `json:"salt"`
		Secret []byte `json:"secret"`
		Nonce  []byte `json:"nonce"`
		Data   []byte `json:"data"`
	}
	if err := json.Unmarshal(data, &blob); err != nil {
		return fmt.Errorf("malformed users store")
	}
	// M9: explicitly validate the nonce. A truncated/oversized nonce from a
	// partially-written or hand-edited file would otherwise be handed straight
	// to gcm.Open, whose behaviour for a wrong nonce length is
	// version-dependent (error vs panic); a panic here would abort startup
	// with a stack trace instead of the intended fail-closed message.
	if len(blob.Nonce) != gcmNonceSize {
		return fmt.Errorf("malformed users store (nonce length %d)", len(blob.Nonce))
	}
	// GCM ciphertext always carries a 16-byte tag; anything shorter is junk.
	if len(blob.Data) < gcmNonceSize+4 {
		return fmt.Errorf("malformed users store (ciphertext length %d)", len(blob.Data))
	}

	key := blob.Secret
	switch blob.KDF {
	case storeKDFEnv:
		// H8 external-key mode: the file must be decryptable ONLY with the
		// external secret. Missing secret ⇒ fail closed rather than silently
		// starting with no accounts.
		if len(extSecret) == 0 {
			return fmt.Errorf("users store was written with an external key but neither %s nor %s is set in the environment", envStoreSecret, envStoreSecretFile)
		}
		if len(blob.Salt) < storeSaltSize {
			return fmt.Errorf("malformed users store (salt length %d)", len(blob.Salt))
		}
		s.external = true
		s.salt = blob.Salt
		key = deriveStoreKey(extSecret, blob.Salt)
	default:
		if len(blob.Secret) != 32 {
			return fmt.Errorf("malformed users store")
		}
	}

	plaintext, err := decryptUsers(key, blob.Nonce, blob.Data)
	if err != nil {
		if blob.KDF == storeKDFEnv {
			return fmt.Errorf("decrypting users store: %w (the external key changed, or users.json was copied from another deployment)", err)
		}
		return fmt.Errorf("decrypting users store: %w", err)
	}
	s.users = make(map[string]*userRecord)
	if len(plaintext) > 0 {
		if err := json.Unmarshal(plaintext, &s.users); err != nil {
			return fmt.Errorf("parsing users: %w", err)
		}
	}

	// H8 migration: an inline-key file plus a now-configured external secret is
	// rewritten in external-key form on the next persist (newAuthStore persists
	// immediately, after backing the file up). Session cookies are signed with
	// the store key, so this logs everyone out once — expected when the key
	// source changes.
	if blob.KDF != storeKDFEnv && len(extSecret) > 0 {
		salt := make([]byte, storeSaltSize)
		if _, err := rand.Read(salt); err != nil {
			return err
		}
		s.external = true
		s.salt = salt
		s.secret = deriveStoreKey(extSecret, salt)
		s.needsRewrite = true
		return nil
	}

	s.secret = key
	return nil
}

// persist AES-256-GCM encrypts the user map and rewrites users.json, writing
// the external-key shape when the store key is not file-resident (H8).
func (s *authStore) persist() error {
	plaintext, err := json.Marshal(s.users)
	if err != nil {
		return err
	}
	nonce := make([]byte, gcmNonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	data := encryptUsers(s.secret, nonce, plaintext)

	var blob []byte
	if s.external {
		blob, err = json.Marshal(map[string]interface{}{
			"kdf":   storeKDFEnv,
			"salt":  s.salt,
			"nonce": nonce,
			"data":  data,
		})
	} else {
		blob, err = json.Marshal(map[string][]byte{"secret": s.secret, "nonce": nonce, "data": data})
	}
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

// M3: argon2id cost parameters. The time cost was 1 until the OWASP-minimum
// bump to t=3. The stored format ("argon2id$<salt>$<hash>") records no
// parameters, so a hash's cost cannot be read back from it — a bare bump would
// therefore have locked out every existing account. Verification consequently
// tries the current cost first and falls back to the legacy cost
// (verifyPasswordAcceptLegacy), and a login that only matched at the legacy
// cost is re-hashed at the current cost and persisted: existing users are
// upgraded silently on their next login.
const (
	argon2TimeCost       = 3
	argon2LegacyTimeCost = 1
	argon2MemoryKiB      = 64 * 1024
	argon2Threads        = 4
	argon2KeyLen         = 32
	argon2SaltLen        = 16
)

// hashPasswordWithCost derives an argon2id hash at an explicit time cost.
func hashPasswordWithCost(password string, time uint32) (string, error) {
	salt := make([]byte, argon2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("salt generation: %w", err)
	}
	h := argon2.IDKey([]byte(password), salt, time, argon2MemoryKiB, argon2Threads, argon2KeyLen)
	return fmt.Sprintf("argon2id$%s$%s", base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(h)), nil
}

// hashPassword derives an argon2id hash at the current cost (t=3).
func hashPassword(password string) (string, error) {
	return hashPasswordWithCost(password, argon2TimeCost)
}

// hashSem bounds concurrent argon2id derivations (L10). Each derivation
// allocates 64 MB; holding it under store.mu stalls every login and gate
// check, and moving it out of the lock would otherwise leave the count
// unbounded (first-run registration needs no session at all). Verifications
// take the same semaphore (S-4) — they cost exactly what a hash costs.
var hashSem = make(chan struct{}, 2)

// hashPasswordLimited is hashPassword plus the global derivation cap.
func hashPasswordLimited(password string) (string, error) {
	hashSem <- struct{}{}
	defer func() { <-hashSem }()
	return hashPassword(password)
}

// verifyPasswordAtCost checks a password against a stored argon2id hash of the
// form "argon2id$<salt>$<hash>" at an explicit time cost.
func verifyPasswordAtCost(password, stored string, time uint32) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 3 || parts[0] != "argon2id" {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[1])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[2])
	if err1 != nil || err2 != nil {
		return false
	}
	h := argon2.IDKey([]byte(password), salt, time, argon2MemoryKiB, argon2Threads, uint32(len(want)))
	return subtle.ConstantTimeCompare(h, want) == 1
}

// verifyPassword checks a password against a stored hash at the CURRENT cost.
// Unknown-user logins pass the startup-derived dummyHash (see
// setupAuthRoutes) so every login costs exactly one 64MB argon2id derivation
// regardless of whether the username exists.
func verifyPassword(password, stored string) bool {
	return verifyPasswordAtCost(password, stored, argon2TimeCost)
}

// verifyPasswordAcceptLegacy is verifyPassword plus the pre-bump fallback.
// ok reports whether the password matches at either cost; legacy is true only
// when it matched at the legacy cost — the caller should then re-hash at the
// current cost and persist (upgrade-on-login).
func verifyPasswordAcceptLegacy(password, stored string) (ok, legacy bool) {
	if verifyPasswordAtCost(password, stored, argon2TimeCost) {
		return true, false
	}
	if verifyPasswordAtCost(password, stored, argon2LegacyTimeCost) {
		return true, true
	}
	return false, false
}

// verifyPasswordLimited runs a dual-cost verification under the global
// derivation cap (S-4). Without it, a spread of source IPs could each pay a
// full 64 MB derivation concurrently: hashSem had only ever guarded hashing.
func verifyPasswordLimited(password, stored string) (ok, legacy bool) {
	hashSem <- struct{}{}
	defer func() { <-hashSem }()
	return verifyPasswordAcceptLegacy(password, stored)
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

// S-4/S-6: hard caps on credential fields. argon2's compression pass is linear
// in password bytes, so an unbounded password converts the 10 MB body limit
// into unbounded server-side work per attempt; 1 KB is far beyond any real
// passphrase. Usernames become map keys, log-line contents and payload bytes
// inside that user's session cookies, so they get a charset rule too.
const (
	maxPasswordBytes = 1024
	maxUsernameLen   = 64
)

// usernamePattern is enforced after normalization (lowercase + trim) at every
// entry point that creates an account (S-6).
var usernamePattern = regexp.MustCompile(`^[a-z0-9_.-]{1,64}$`)

// truncateForLog bounds a client-supplied field before it reaches the log, so a
// hostile multi-megabyte username cannot bloat every log line and journal entry
// (S-6).
func truncateForLog(s string) string {
	const max = 96
	if len(s) <= max {
		return s
	}
	return fmt.Sprintf("%s...(truncated, %d bytes)", s[:max], len(s))
}

// validUsername reports whether a NORMALIZED username is acceptable.
func validUsername(username string) bool {
	return len(username) <= maxUsernameLen && usernamePattern.MatchString(username)
}

// issueSession builds the cookie value "<b64 payload>.<b64 hmac>". pv is the
// user's password version (S-5): gates reject a cookie whose version no longer
// matches the stored record, which is what makes a password change revoke the
// user's other devices.
func issueSession(key []byte, username string, exp time.Time, pv int) string {
	payload, _ := json.Marshal(struct {
		U string `json:"u"`
		E int64  `json:"e"`
		V int    `json:"v"`
	}{username, exp.Unix(), pv})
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
func parseSession(key []byte, cookie string) (string, time.Time, int, bool) {
	if sessionRejectReason(key, cookie) != "valid" {
		return "", time.Time{}, 0, false
	}
	dot := strings.LastIndex(cookie, ".")
	payloadB64, _ := cookie[:dot], cookie[dot+1:]
	payload, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return "", time.Time{}, 0, false
	}
	var s struct {
		U string `json:"u"`
		E int64  `json:"e"`
		V int    `json:"v"`
	}
	if err := json.Unmarshal(payload, &s); err != nil || s.U == "" {
		return "", time.Time{}, 0, false
	}
	exp := time.Unix(s.E, 0)
	return s.U, exp, s.V, true
}

// sessionSecure mirrors cfg.Auth.SecureCookies, flipped once at startup (L12).
// HttpOnly + SameSite=Lax already cover cross-site POST abuse; Secure is the
// piece that matters only once something terminates TLS in front of the server,
// and it must stay false on plain-HTTP LAN installs or the cookie would never
// be sent at all. Kept as an atomic so the cookie helpers don't need the config
// threaded through every call.
var sessionSecure atomic.Bool

func setSessionCookie(c *gin.Context, secret []byte, username string, exp time.Time, pv int) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     sessionCookieName,
		Value:    issueSession(sessionKey(secret), username, exp, pv),
		Path:     "/",
		MaxAge:   int(time.Until(exp).Seconds()),
		HttpOnly: true,
		Secure:   sessionSecure.Load(),
		SameSite: http.SameSiteLaxMode,
	})
}

func clearSessionCookie(c *gin.Context) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: sessionSecure.Load(), SameSite: http.SameSiteLaxMode,
	})
}

// sessionUser validates the session cookie (HMAC + expiry) and performs the
// sliding refresh, but does NOT verify that the referenced user record still
// exists. Callers that already hold store.mu MUST use this variant — the
// store check takes store.mu.RLock, and Go's RWMutex would deadlock on a
// nested RLock with a writer queued in between. Every gate should use
// authStore.currentUser instead.
func sessionUser(c *gin.Context, secret []byte) (string, time.Time, int) {
	ck, err := c.Request.Cookie(sessionCookieName)
	if err != nil {
		return "", time.Time{}, 0
	}
	user, exp, pv, ok := parseSession(sessionKey(secret), ck.Value)
	if !ok {
		return "", time.Time{}, 0
	}
	// Sliding refresh: re-issue when within 7 days of expiry. The password
	// version is carried over unchanged — refreshing is not a re-login, so it
	// must not silently re-validate a revoked cookie either.
	if time.Until(exp) < sessionRefreshWin {
		setSessionCookie(c, secret, user, time.Now().Add(sessionTTL), pv)
	}
	return user, exp, pv
}

// currentUser returns the signed-in username and expiry, or empty string.
//
// H6: the session cookie is stateless, so HMAC + expiry alone would keep a
// deleted (or renamed) user's cookie valid for the remaining TTL — up to 30
// days of full images/h-manga access. adminGate/requireAdmin always consulted
// the store and therefore revoked correctly; every other gate did not. The
// store lookup makes revocation uniform: deleting a user invalidates their
// sessions on the next request, on every gate.
//
// S-5: the same lookup now also compares the cookie's password version against
// the record's. Deleting a user revokes by making the record absent; changing a
// password revokes by bumping the version. Because EVERY gate funnels through
// here, no individual handler needs to know about either.
func (s *authStore) currentUser(c *gin.Context) (string, time.Time) {
	user, exp, pv := sessionUser(c, s.secret)
	if user == "" {
		return "", time.Time{}
	}
	s.mu.RLock()
	rec, exists := s.users[strings.ToLower(user)]
	if exists && rec.PwVersion != pv {
		exists = false
	}
	s.mu.RUnlock()
	if !exists {
		return "", time.Time{}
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
		user, _ := store.currentUser(c)
		if user == "" {
			logSessionReject(c, store, "requireAuth")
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
func logSessionReject(c *gin.Context, store *authStore, gate string) {
	reason := "no-cookie"
	if ck, err := c.Request.Cookie(sessionCookieName); err == nil {
		key := sessionKey(store.secret)
		reason = sessionRejectReason(key, ck.Value)
		// H6: a correctly-signed, unexpired cookie whose user record no longer
		// exists is rejected by authStore.currentUser. Report it as such
		// instead of logging a rejection with reason "valid".
		if reason == "valid" {
			if user, _, pv, ok := parseSession(key, ck.Value); ok {
				store.mu.RLock()
				rec, exists := store.users[strings.ToLower(user)]
				if !exists {
					reason = "deleted-user"
				} else if rec.PwVersion != pv {
					// S-5: this is the expected diagnostic when a password
					// change revokes a cookie from another device.
					reason = "stale-password"
				}
				store.mu.RUnlock()
			}
		}
	}
	// Throttle: a client with a broken cookie polling gated endpoints used to
	// emit one line (under the log ring's mutex + one syscall to an
	// unbuffered file) per request, serializing every logging handler behind
	// the spam. One line per (ip, gate, reason) per 30s keeps the
	// diagnostic, drops the flood.
	key := gate + "|" + reason + "|" + c.ClientIP()
	now := time.Now()
	rejectLogMu.Lock()
	last, seen := rejectLogAt[key]
	if seen && now.Sub(last) < 30*time.Second {
		rejectLogMu.Unlock()
		return
	}
	rejectLogAt[key] = now
	if len(rejectLogAt) > 1024 { // bounded growth: sweep stale keys
		for k, t := range rejectLogAt {
			if now.Sub(t) > 5*time.Minute {
				delete(rejectLogAt, k)
			}
		}
	}
	rejectLogMu.Unlock()
	log.Printf("[AUTH] 401 gate=%s path=%s reason=%s ip=%s", gate, c.Request.URL.Path, reason, c.ClientIP())
}

var (
	rejectLogMu sync.Mutex
	rejectLogAt = map[string]time.Time{}
)

// loginLimiter is a small sliding-window rate limiter for /api/auth/login
// (M2): 10 failed logins per source IP within a 5-minute window. Each
// attempt costs a 64MB argon2id derivation, so without this an
// unauthenticated attacker could force large concurrent memory allocations.
// Sized for a handful of concurrent clients; map entries are pruned on each
// check, so stale IPs' entries are freed lazily.
//
// It also throttles /api/auth/change-password (S-5) under the key
// "pwchange:<username>" — per USER rather than per IP, because the thing being
// guessed there is a single account's current password.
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
	// The per-IP prune below only frees the checked IP's entry; a spread of
	// distinct IPs grew the map without bound. Sweep occasionally.
	if len(loginLimiter.failed) > 256 {
		for ip, ts := range loginLimiter.failed {
			if len(pruneTimestamps(ts, cutoff)) == 0 {
				delete(loginLimiter.failed, ip)
			}
		}
	}
	kept := loginLimiter.failed[src][:0]
	for _, t := range loginLimiter.failed[src] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	loginLimiter.failed[src] = append(kept, now)
	return len(loginLimiter.failed[src]) > 10
}

// pruneTimestamps returns ts with entries before cutoff dropped, without
// modifying the input slice. Used by the loginLimiter map sweep.
func pruneTimestamps(ts []time.Time, cutoff time.Time) []time.Time {
	out := make([]time.Time, 0, len(ts))
	for _, t := range ts {
		if t.After(cutoff) {
			out = append(out, t)
		}
	}
	return out
}

// loginLimited is the read-only peek callers must consult BEFORE the expensive
// derivation (S-4). Previously the limiter was only consulted after a full
// argon2id verify, so an IP already over the limit kept paying 64 MB of work
// per attempt. This records nothing — loginFailed stays the recording call.
// The same window is reused for change-password attempts, keyed by user
// (S-5), which is why the parameter is a key rather than strictly an IP.
func loginLimited(key string) bool {
	loginLimiter.Lock()
	defer loginLimiter.Unlock()
	cutoff := time.Now().Add(-5 * time.Minute)
	kept := 0
	for _, t := range loginLimiter.failed[key] {
		if t.After(cutoff) {
			kept++
		}
	}
	return kept > 10
}

// requireAdmin requires an admin-role session.
func requireAdmin(store *authStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		user, _ := store.currentUser(c)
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
		if user, _ := store.currentUser(c); user != "" {
			c.Header("Cache-Control", "private")
			c.Next()
			return
		}
		logSessionReject(c, store, "mediaGate")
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
			if user, _ := a.store.currentUser(c); user != "" {
				c.Header("Cache-Control", "private")
				c.Next()
				return
			}
			logSessionReject(c, a.store, "readGate")
			c.Header("Cache-Control", "no-store")
			c.AbortWithStatusJSON(401, gin.H{"error": "Authentication required"})
			return
		}
		// Non-manga section read.
		if user, _ := a.store.currentUser(c); user != "" {
			c.Header("Cache-Control", "private")
			c.Next()
			return
		}
		logSessionReject(c, a.store, "readGate")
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
		user, _ := a.store.currentUser(c)
		if user == "" {
			logSessionReject(c, a.store, "adminGate")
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
	// L12: latch the Secure-cookie preference before any cookie can be issued.
	sessionSecure.Store(cfg.Auth.SecureCookies)
	if cfg.Auth.SecureCookies {
		log.Printf("[AUTH] Session cookies marked Secure (auth.secure_cookies=true) — only serve the app over HTTPS in this mode")
	}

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
		// S-6: a username is a map key, a log line and payload bytes inside
		// every cookie this user gets, so it gets a charset rule as well as a
		// length cap. S-4: the password gets an upper bound too — argon2's
		// work scales with password bytes.
		if !validUsername(username) {
			c.JSON(400, gin.H{"error": "username must be 1-64 characters of a-z, 0-9, '_', '.' or '-' (lowercase)"})
			return
		}
		if len(req.Password) < 8 || len(req.Password) > maxPasswordBytes {
			c.JSON(400, gin.H{"error": fmt.Sprintf("password must be 8-%d characters", maxPasswordBytes)})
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
			// store.mu is held here, so this MUST be the lock-free parse
			// variant: store.currentUser would take a nested RLock.
			user, _, pv := sessionUser(c, store.secret)
			rec := store.users[strings.ToLower(user)]
			if user == "" {
				store.mu.RUnlock()
				c.Header("Cache-Control", "no-store")
				c.JSON(401, gin.H{"error": "Authentication required"})
				return
			}
			if rec != nil && rec.Role == "admin" && rec.PwVersion == pv {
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

		// L10: derive the hash OUTSIDE store.mu. A 64 MB argon2id derivation
		// under the write lock blocks every login (RLock) and every gate check
		// for its full duration. An advisory existence check under RLock first
		// avoids spending a derivation on the common duplicate-username case;
		// authoritative dedup still happens under the write lock below.
		store.mu.RLock()
		_, dup := store.users[username]
		store.mu.RUnlock()
		if dup {
			c.JSON(409, gin.H{"error": "Username already taken"})
			return
		}
		pwHash, hashErr := hashPasswordLimited(req.Password)
		if hashErr != nil {
			c.JSON(500, gin.H{"error": "Failed to hash password"})
			return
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
		ip := c.ClientIP()
		// S-4: consult the limiter BEFORE the derivation. An IP already over
		// the limit used to pay a full 64 MB argon2id derivation on every
		// attempt, because loginFailed was only reached after verifying.
		if loginLimited(ip) {
			log.Printf("[AUTH] Login rate-limited for %q from %s", truncateForLog(req.Username), ip)
			c.Header("Retry-After", "60")
			c.JSON(429, gin.H{"error": "Too many failed attempts — try again later"})
			return
		}
		// S-4: an oversized password is never derived against at all. argon2's
		// compression pass is linear in password bytes, so this one check caps
		// the work a 10 MB body can force. No store read happens here, so it
		// cannot leak account existence.
		if len(req.Password) > maxPasswordBytes {
			c.Header("Cache-Control", "no-store")
			c.JSON(401, gin.H{"error": "Invalid username or password"})
			return
		}
		username := strings.ToLower(strings.TrimSpace(req.Username))
		// S-6: a malformed or oversized username still pays exactly one
		// derivation (against the dummy hash) so response timing stays
		// account-independent, and the raw value never reaches the store or a
		// log line.
		nameOK := validUsername(username)
		store.mu.RLock()
		rec := store.users[username]
		stored := dummyHash // timing equalizer for unknown users (M2)
		pv := 0
		if rec != nil {
			stored = rec.Argon2Hash
			pv = rec.PwVersion
		}
		store.mu.RUnlock()
		if !nameOK {
			stored, pv = dummyHash, 0
		}
		ok, legacy := verifyPasswordLimited(req.Password, stored)
		if !ok || !nameOK {
			// Record only: the next attempt from this IP trips the
			// loginLimited peek above, so the request that crosses the limit
			// gets a plain 401 instead of a 429.
			loginFailed(ip)
			log.Printf("[AUTH] Failed login for %q from %s", truncateForLog(username), ip)
			c.JSON(401, gin.H{"error": "Invalid username or password"})
			return
		}
		if legacy {
			// M3 upgrade-on-login: this hash predates the t=3 bump. Re-derive
			// at the current cost (outside store.mu, under hashSem) and
			// publish it, re-checking under the write lock that the stored
			// hash did not change while the lock was released.
			if newHash, herr := hashPasswordLimited(req.Password); herr == nil {
				store.mu.Lock()
				if cur := store.users[username]; cur != nil && cur.Argon2Hash == stored {
					cur.Argon2Hash = newHash
					if perr := store.persist(); perr != nil {
						log.Printf("[AUTH] WARNING: could not persist upgraded hash for %q: %v", username, perr)
					} else {
						log.Printf("[AUTH] Upgraded %q password hash to argon2id t=%d", username, argon2TimeCost)
					}
				}
				store.mu.Unlock()
			}
		}
		exp := time.Now().Add(sessionTTL)
		setSessionCookie(c, store.secret, username, exp, pv)
		log.Printf("[AUTH] Login: %s from %s", username, ip)
		c.JSON(200, gin.H{"username": username})
	})

	api.POST("/auth/logout", func(c *gin.Context) {
		clearSessionCookie(c)
		c.JSON(200, gin.H{"success": true})
	})

	api.GET("/auth/me", func(c *gin.Context) {
		user, _ := store.currentUser(c)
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
		user, _ := store.currentUser(c)
		if user == "" {
			c.Header("Cache-Control", "no-store")
			c.JSON(401, gin.H{"error": "Authentication required"})
			return
		}
		var req struct {
			Old  string `json:"old"`
			Next string `json:"next"`
		}
		// S-4/S-5: bound both fields — `next` keeps its 8-char floor and gains
		// a byte cap, `old` gains the byte cap so a brute-force attempt cannot
		// force an oversized derivation.
		if err := c.ShouldBindJSON(&req); err != nil || len(req.Next) < 8 || len(req.Next) > maxPasswordBytes || len(req.Old) > maxPasswordBytes {
			c.JSON(400, gin.H{"error": fmt.Sprintf("next password must be 8-%d characters", maxPasswordBytes)})
			return
		}
		// S-5: a wrong old password used to cost one unthrottled argon2
		// derivation per attempt, at any concurrency. Reuse the login limiter,
		// keyed by USER rather than IP: the guess target is one account's
		// current password, so spreading attempts across source IPs must not
		// raise the budget.
		cpKey := "pwchange:" + strings.ToLower(user)
		if loginLimited(cpKey) {
			c.Header("Cache-Control", "no-store")
			c.Header("Retry-After", "60")
			c.JSON(429, gin.H{"error": "Too many incorrect password attempts — try again later"})
			return
		}
		// L10: read the existing hash under RLock, then run BOTH argon2id
		// derivations without holding store.mu. Previously the write lock was
		// held across verify + rehash (two 64 MB derivations plus a disk
		// write), stalling every concurrent login and gate check.
		store.mu.RLock()
		rec := store.users[strings.ToLower(user)]
		oldHash := ""
		pv := 0
		if rec != nil {
			oldHash = rec.Argon2Hash
			pv = rec.PwVersion
		}
		store.mu.RUnlock()
		if oldHash == "" {
			c.Header("Cache-Control", "no-store")
			c.JSON(401, gin.H{"error": "Unknown user"})
			return
		}
		if ok, _ := verifyPasswordLimited(req.Old, oldHash); !ok {
			loginFailed(cpKey) // record only; enforcement is the peek above
			c.Header("Cache-Control", "no-store")
			c.JSON(403, gin.H{"error": "Current password is incorrect"})
			return
		}
		nextHash, hashErr := hashPasswordLimited(req.Next)
		if hashErr != nil {
			c.JSON(500, gin.H{"error": "Failed to hash password"})
			return
		}
		// Re-take the write lock and confirm nothing changed while it was
		// released (concurrent change, or deletion of this very user).
		store.mu.Lock()
		rec = store.users[strings.ToLower(user)]
		if rec == nil || rec.Argon2Hash != oldHash {
			store.mu.Unlock()
			c.Header("Cache-Control", "no-store")
			c.JSON(401, gin.H{"error": "Unknown user"})
			return
		}
		rec.Argon2Hash = nextHash
		// S-5: bump the password version so every cookie minted under the old
		// password — i.e. every OTHER device — is rejected on its next request.
		// The replacement hash is derived at the current cost, so this also
		// upgrades a pre-bump (t=1) hash as a side effect.
		rec.PwVersion = pv + 1
		newPV := rec.PwVersion
		err := store.persist()
		store.mu.Unlock()
		if err != nil {
			c.JSON(500, gin.H{"error": "Failed to persist password change"})
			return
		}
		// Re-issue THIS device's cookie with the bumped version so changing a
		// password does not log out the very session that changed it.
		setSessionCookie(c, store.secret, user, time.Now().Add(sessionTTL), newPV)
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
	// S-3: the :3001 engine registered nothing but Recovery, so it had none of
	// the :3000 engine's safety middlewares. The body cap is the one that
	// matters most: POST /api/admin/users fed an arbitrarily large password
	// straight into argon2 (work is linear in password bytes). Admin user JSON
	// is tiny, so 1 MB is generous. No rate limiter is added here: this
	// listener is LAN + admin-session gated, and hashSem now bounds
	// derivation cost regardless of caller.
	ar.Use(MaxBodySize(1 << 20))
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
		// S-3/S-6: apply the same rules /auth/register has always enforced.
		// This endpoint previously accepted any password length (no ≥8 floor,
		// no cap) and any username at all.
		if !validUsername(username) {
			c.JSON(400, gin.H{"error": "username must be 1-64 characters of a-z, 0-9, '_', '.' or '-' (lowercase)"})
			return
		}
		if len(req.Password) < 8 || len(req.Password) > maxPasswordBytes {
			c.JSON(400, gin.H{"error": fmt.Sprintf("password must be 8-%d characters", maxPasswordBytes)})
			return
		}
		// S-3 (the full-server freeze primitive): the derivation used to run
		// while holding store.mu.Lock(), so a single large password stalled
		// every login and every gated request process-wide for its duration.
		// Mirror the register handler: advisory duplicate check under RLock,
		// hash OUTSIDE the lock under hashSem, authoritative re-check under
		// the write lock.
		store.mu.RLock()
		_, dup := store.users[username]
		store.mu.RUnlock()
		if dup {
			c.JSON(409, gin.H{"error": "Username already taken"})
			return
		}
		pwHash, hashErr := hashPasswordLimited(req.Password)
		if hashErr != nil {
			c.JSON(500, gin.H{"error": "Failed to hash password"})
			return
		}
		store.mu.Lock()
		if _, exists := store.users[username]; exists {
			store.mu.Unlock()
			c.JSON(409, gin.H{"error": "Username already taken"})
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
		// S-7: TrimSpace so "  bob  " resolves to the same record every other
		// entry point uses; and only persist when something actually changed,
		// so a DELETE for an unknown user no longer re-encrypts and rewrites
		// the whole store on every miss.
		username := strings.ToLower(strings.TrimSpace(c.Param("username")))
		store.mu.Lock()
		_, exists := store.users[username]
		if exists && len(store.users) == 1 {
			store.mu.Unlock()
			c.JSON(400, gin.H{"error": "Cannot remove the last user"})
			return
		}
		if !exists {
			store.mu.Unlock()
			c.JSON(404, gin.H{"error": "Unknown user"})
			return
		}
		delete(store.users, username)
		err := store.persist()
		store.mu.Unlock()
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