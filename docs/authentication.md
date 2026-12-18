# Authentication & Access Control

## Overview

Media Viewer supports optional authentication. When disabled (`auth.enabled: false`), the server behaves exactly as before — every section is public. When enabled, only the **Manga** section is publicly readable; Images, H-Manga, tag editing, console logs, metrics, and scan triggers require a signed-in user.

## Data Storage

- `users.json` — created on first use, in the directory set by the `MV_USERS_DIR` environment variable, defaulting to the directory containing `config.json`. Container deployments **must** set `MV_USERS_DIR=/app/data` (the compose file does): the config lives at `/app/config.json` on the read-only container layer, and without the override the store cannot be created there, so an auth-enabled deployment fails closed at boot. Two key modes:
  - **External key (recommended, set `MV_STORE_SECRET` or `MV_STORE_SECRET_FILE`)** — the store key is `SHA-256("media-viewer-store-v1|" + secret + "|" + salt)` with a per-file random salt; the key is **never written to disk**. A store written this way carries `"kdf": "env"` and fails closed at boot if the secret is missing or changed.
  - **Legacy inline key (default when the env var is unset)** — a 32-byte random `auth_secret` is stored inside the file's header. Because the same secret also keys the session HMAC (`HMAC-SHA256("session|" + auth_secret)`), anyone who can read `users.json` recovers every argon2 hash **and** can forge an admin session cookie. This mode is obfuscation, not encryption; the server logs a loud WARNING at boot when it is active. See `docker/README.md` §3 for enabling the external key on a deployment.
  Enabling the external key on an existing store migrates the file automatically on next boot and leaves a `users.json.pre-external-key` backup (mode `0600`) — that backup is plaintext-equivalent to the old store, so delete it once you are confident rather than keeping it forever.
- Password hashes use **argon2id** (memory 64 MB, parallelism 4, time cost **3** — OWASP minimum). Hashes minted before the t=3 bump (t=1) still verify: verification falls back to the legacy cost and the matching login silently re-hashes the account at the current cost and persists it (upgrade-on-login). A password change also re-hashes at the current cost. No reversible password material is stored.
- Record shape: `{ username, argon2Hash, role: "admin" | "user", created, pwVersion }`. Usernames are unique and case-insensitive (normalized to lowercase) and must match `[a-z0-9_.-]{1,64}`. `pwVersion` (absent → `0` on legacy records) is the session-revocation counter — see Sessions.

## First-Run Bootstrap

The store starts empty. The **first** `POST /api/auth/register` call succeeds without auth and creates an `admin`-role user. Every subsequent registration requires an admin session and can be disabled with `auth.allow_registration: false` in `config.json`.

## Sessions

- Issued as an `HttpOnly; SameSite=Lax` cookie named `mv_session`: `<base64url(payload)>.<base64url(hmac)>`, payload = `{"u":"<username>","e":<unix-exp>,"v":<pwVersion>}`.
- HMAC-SHA256 signature keyed by `HMAC-SHA256("session|" + auth_secret)`.
- 30-day expiry with sliding refresh: any authenticated request within 7 days of expiry re-issues the cookie, carrying `v` unchanged (a refresh is not a re-login, so it never re-validates a revoked cookie).
- Stateless — no server-side session store; logout clears the cookie client-side. Every gate funnels through `authStore.currentUser`, which is where both revocation paths are enforced:
  - **Deleting a user** invalidates their sessions on the next request (record absent).
  - **Changing a password** bumps `pwVersion`, so every cookie minted under the old password — i.e. every other device — is rejected with `401`/reason `stale-password` on its next request. The device that performed the change gets a re-issued cookie and stays signed in. Logs for other devices show `[AUTH] 401 gate=… reason=stale-password`.
- Cookie versions default to `0` on both sides (legacy records, pre-`v` cookies), so shipping this format change logs nobody out.
- Rotating the store key (`auth_secret`) invalidates all sessions (users simply re-login).

## Endpoints

| Endpoint | Method | Auth | Description |
|----------|--------|------|-------------|
| `/api/auth/login` | POST | none | `{username, password}` → sets session cookie. 10 failures per source IP per 5 min → `429` |
| `/api/auth/logout` | POST | session | Clears the cookie |
| `/api/auth/me` | GET | session | Returns `{username, role}` |
| `/api/auth/register` | POST | special | First call bootstraps admin; later calls need admin + `allow_registration`. Username must match `[a-z0-9_.-]{1,64}`; password 8–1024 bytes |
| `/api/auth/change-password` | POST | session | `{old, next}` — bumps `pwVersion`, so **every other device is logged out** on its next request; wrong-`old` attempts are throttled 10 per user per 5 min → `429` |
| `/api/admin/users` | GET | admin + LAN | List users |
| `/api/admin/users` | POST | admin + LAN | `{username, password, role}` — add |
| `/api/admin/users/:username` | DELETE | admin + LAN | Remove user |

## Access Matrix

| Resource | Anonymous | User | Admin |
|----------|-----------|------|-------|
| `GET /api/health`, `/api/config`, static assets, `login.html` | ✓ | ✓ | ✓ |
| **Manga section** (files/folders read, thumbnails, media with `section=manga`) | ✓ | ✓ | ✓ |
| Images / H-Manga sections (read) | 401 | ✓ | ✓ |
| Tag mutation, `/api/logs`, `/api/metrics` | 401 | 403 | ✓ |
| Scan / reindex triggers | 401 | 403 | ✓ |
| User administration | ✗ | ✗ | ✓ (LAN-only) |

Media/thumbnail handlers inspect the `section` query: manga media is served to anonymous clients; everything else runs the auth gate. All gated responses set `Cache-Control: private` (or `no-store`) so shared HTTP caches never store authenticated content.

## Local-Network Admin API

The admin user-management endpoints additionally require the request source IP to be **RFC1918 private** (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, plus loopback). Requests from public IPs are rejected even with a valid admin session — making the add/remove-user API usable from authorized computers on the same network (phones excluded: only same-network machines manage accounts). The admin listener binds to `auth.admin_listen_addr` (default `:3001`).

Two properties of this listener are worth knowing before deploying:

- **It is proxy-blind by construction.** The LAN check reads `c.Request.RemoteAddr`, which makes it immune to `X-Forwarded-For` spoofing — but it also means a reverse proxy in front of `:3001` makes *every* request look like it came from the proxy's (loopback) address. **Never front `:3001` with a proxy**; if it must not be reachable at all, bind `auth.admin_listen_addr` to `127.0.0.1:3001` instead.
- **Request bodies are capped at 1 MB** and password hashing runs outside the store lock. Both exist because a large `password` string used to be fed to argon2 while holding `store.mu` for its full derivation — one 10 MB password stalled every login and every gated request in the process.

## Configuration

```json
{
  "auth": {
    "enabled": false,
    "allow_registration": true,
    "admin_listen_addr": ":3001"
  }
}
```

- `auth.enabled: false` (default) — no auth anywhere; `/api/admin/*` disabled.
- `MV_USERS_DIR` (environment) — directory for `users.json`; defaults to the config file's directory. Container deployments must set it to the persistent data volume.
- `MV_STORE_SECRET` / `MV_STORE_SECRET_FILE` (environment) — key material kept **outside** `users.json` (see Data Storage). `_FILE` wins, so a mounted secret file can hold the value instead of the environment. Without either, the store runs in legacy inline-key mode and logs a startup WARNING. Enabling it on an existing store migrates it on next boot.
- Rotating the store key invalidates all sessions (users re-login); it does **not** affect password hashes (argon2 hashes are self-contained). Rotating it while the store is already in external-key form fails closed instead: the file can no longer be decrypted.

## Frontend Behavior

- `login.html`: minimal form → `POST /api/auth/login`; on success redirects to `/`.
- `apiService` fetch wrapper: any 401 response redirects to `login.html`.
- `index.html` shows a user menu (username + logout) when `GET /api/auth/me` returns 200, and a sign-in button when auth is enabled but the visitor is anonymous. Anonymous users are **not** redirected from the landing page — the public manga section stays browsable without an account (the app defaults anonymous visitors to the manga section when auth is enabled); only gated routes (images, h-manga, mutations) trigger the login redirect.
- The server-side fuzzy search (`/api/search`) is always scoped to the current section, so anonymous manga browsing can search without hitting the gate.

## Ops Notes

- `users.json` must live on a persistent volume (same one as `config.json`) so users survive container updates.
- Rotating `auth_secret` = forced re-login for every client; call this out before rotating.
- **Fail-closed startup**: with `auth.enabled: true`, an unreadable or corrupt `users.json` prevents boot (fatal error dialog + exit) rather than silently disabling auth. Delete `users.json` to re-bootstrap (all users lost), or set `auth.enabled: false`.
- **Login rate limiting**: 10 failed logins per source IP within a 5-minute sliding window returns 429 with `Retry-After: 60`. Every login costs one 64 MB argon2id derivation, so this also caps memory pressure. The limit is checked **before** the derivation, and derivations (hash and verify alike) are globally capped by a 2-slot semaphore, so a spread of source IPs cannot multiply the cost. The same window also throttles `change-password` wrong-`old` attempts, keyed per **user** (`pwchange:<username>`) rather than per IP. Behind a reverse proxy, all clients share the proxy IP's bucket (trusted proxies default to loopback only).
- **Credential field caps**: passwords are bounded at 1024 bytes (argon2 work scales linearly with password bytes, so an unbounded password converts the 10 MB body limit into unbounded server-side work), and usernames at 64 bytes plus the `[a-z0-9_.-]` charset — they become map keys, log lines, and cookie payload material. Oversized/invalid login input still pays exactly one dummy derivation, so response timing stays account-independent.
- **`config.json` can hold secrets and is written `0600`.** The server rewrites it in place when notifiers are toggled, and the auto-created Gotify app token (plus a configured Discord bot token) land in it. On the Docker deploy the config is bind-mounted from the host, so 0600 matters there; keep real tokens out of tracked config files (`master` may carry dev values, the `docker-proxmox` line is sanitized) and rotate any token that reached a commit — clearing the value in the file is self-healing, since a fresh app token is created and persisted at next boot.
