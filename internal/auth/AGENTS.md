# Auth

## Purpose
Manages user authentication, password policies, session token lifecycle, and anti-abuse CAPTCHA (Proof-of-Work default). There is no local MFA: second factors are KyIdentity's.

## Ownership
Owns session issuance and verification and client-side PoW verification.

## Local Contracts
- `RequestNetwork` exposes the same `ClientIP` result, actual peer trust and TLS/trusted nearest-proxy scheme for G11; untrusted forwarding headers cannot change them.
- Sessions for `must_change_password` users authenticate only GET `/api/auth/me` and POST `/api/auth/change-password` or `/api/auth/logout`; private settings and product actions fail closed. Session issuance is bound to the verified password hash and serialized with replacement.
- Passwords require at least 12 characters (`ValidatePassword`).
- Active sessions are stored with SHA-256 hashed tokens and verified against secure HttpOnly / SameSite cookies or Bearer headers.
- `IssueSSOSession` stores the provider's `sid` and dates the session by the ID token's `iat`, so back-channel logout by `sid` or by subject can end it; it fails with `store.ErrSSOSessionEnded` when that login was already ended.
- Session authentication rejects inactive accounts and deletes their presented session.
- `SignedOut(err)` is the one test for an `AuthenticateRequest` error meaning "no valid session" (`store.ErrNotFound`, `store.ErrSessionExpired`). Any other error is the store failing to answer and must never be read as signed out.
- `RevokeSession` ends every session the request presents (Bearer token and session cookie, which may differ) with one `DeleteSessions` statement and returns its error before touching the cookies, so a failed sign-out ends none and a retry can still end them; `ClearCookies` alone expires them.
- `RestoreCSRFCookie` issues a fresh CSRF cookie only on a GET authenticated by its own session cookie that carries none (never for a Bearer session); `/api/auth/me` calls it so a browser that lost the cookie can sign out.
- A session found on an inactive account is deleted on sight; a failed delete is logged (`slog.Warn`) with the store error only, no user or session data, and the request still reads as signed out.
- PoW solutions must carry unexpired server-signed challenge metadata, and `PoWGuard` accepts each challenge salt once until it expires (bounded set; eviction only reopens a replay after a fresh solve).
- A correct password issues a session directly; stored TOTP state from the removed local MFA is never asked for. `IssueSession` still passes the user's `Credentials()` so the store's grant check holds.
- `ClientIP` is the one client-address helper: the rate limiter and session binding both use it. `X-Forwarded-For` is honoured only when the peer is in `KYPULSE_TRUSTED_PROXIES`, walking the chain from the right past trusted hops; `X-Real-IP` is ignored. Each entry may be a bare IP or `ip:port` (Azure App Service/Application Gateway append the port); anything else ends the walk and falls back to the peer.

## Verification
- `go test -v ./internal/auth/...`

## Child DOX Index
None.
