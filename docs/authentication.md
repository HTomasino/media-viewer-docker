# Authentication & Access Control

## Overview

Media Viewer supports optional authentication. When disabled (`auth.enabled: false`), the server behaves exactly as before — every section is public. When enabled, only the **Manga** section is publicly readable; Images, H-Manga, tag editing, console logs, metrics, and scan triggers require a signed-in user.

## Data Storage

- `users.json` — created on first use, in the directory set by the `MV_USERS_DIR` environment variable, defaulting to the directory containing `config.json`. **Encrypted at rest** with AES-256-GCM; the encryption key is derived from a 32-byte random `auth_secret` auto-generated on first run and stored inside the encrypted file's header. Anyone with filesystem access can decrypt — the encryption avoids casual plaintext credential exposure (backups, drive images), not host compromise. Container deployments **must** set `MV_USERS_DIR=/app/data` (the compose file does): the config lives at `/app/config.json` on the read-only container layer, and without the override the store cannot be created there, so an auth-enabled deployment fails closed at boot.
- Password hashes use **argon2id** (memory 64 MB, iterations 1, parallelism 4). No reversible password material is stored.
- Record shape: `{ username, argon2Hash, role: "admin" | "user", created }`. Usernames are unique and case-insensitive (normalized to lowercase).

## First-Run Bootstrap

The store starts empty. The **first** `POST /api/auth/register` call succeeds without auth and creates an `admin`-role user. Every subsequent registration requires an admin session and can be disabled with `auth.allow_registration: false` in `config.json`.

## Sessions

- Issued as an `HttpOnly; SameSite=Lax` cookie named `mv_session`: `<base64url(payload)>.<base64url(hmac)>`, payload = `{"u":"<username>","e":<unix-exp>}`.
- HMAC-SHA256 signature keyed by `HMAC-SHA256("session|" + auth_secret)`.
- 30-day expiry with sliding refresh: any authenticated request within 7 days of expiry re-issues the cookie.
- Stateless — no server-side session store; logout clears the cookie. Rotating `auth_secret` invalidates all sessions (users simply re-login).

## Endpoints

| Endpoint | Method | Auth | Description |
|----------|--------|------|-------------|
| `/api/auth/login` | POST | none | `{username, password}` → sets session cookie |
| `/api/auth/logout` | POST | session | Clears the cookie |
| `/api/auth/me` | GET | session | Returns `{username, role}` |
| `/api/auth/register` | POST | special | First call bootstraps admin; later calls need admin + `allow_registration` |
| `/api/auth/change-password` | POST | session | `{old, next}` |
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
- Rotating `auth_secret` invalidates all sessions (users re-login); it does **not** affect password hashes (argon2 hashes are self-contained).

## Frontend Behavior

- `login.html`: minimal form → `POST /api/auth/login`; on success redirects to `/`.
- `apiService` fetch wrapper: any 401 response redirects to `login.html`.
- `index.html` shows a user menu (username + logout) when `GET /api/auth/me` returns 200, and a sign-in button when auth is enabled but the visitor is anonymous. Anonymous users are **not** redirected from the landing page — the public manga section stays browsable without an account (the app defaults anonymous visitors to the manga section when auth is enabled); only gated routes (images, h-manga, mutations) trigger the login redirect.
- The server-side fuzzy search (`/api/search`) is always scoped to the current section, so anonymous manga browsing can search without hitting the gate.

## Ops Notes

- `users.json` must live on a persistent volume (same one as `config.json`) so users survive container updates.
- Rotating `auth_secret` = forced re-login for every client; call this out before rotating.
- **Fail-closed startup**: with `auth.enabled: true`, an unreadable or corrupt `users.json` prevents boot (fatal error dialog + exit) rather than silently disabling auth. Delete `users.json` to re-bootstrap (all users lost), or set `auth.enabled: false`.
- **Login rate limiting**: 10 failed logins per source IP within a 5-minute sliding window returns 429 with `Retry-After: 60`. Every login costs one 64 MB argon2id derivation, so this also caps memory pressure. Behind a reverse proxy, all clients share the proxy IP's bucket (trusted proxies default to loopback only).