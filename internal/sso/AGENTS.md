# SSO

## Purpose
Provides unified Single Sign-On federation for KySignOn, Generic OpenID Connect (Google, Microsoft Entra ID, Okta, Keycloak), and SAML 2.0 Service Provider (SP).

## Ownership
Owns the application adapters around OAuth/OIDC login, KySignOn HMAC-SHA256 signed directory sync webhooks, and SAML metadata publication.

## Local Contracts
- `KySignOnClient.HandleSyncWebhook` refuses signing keys below
  `crypto.MinHMACKeyBytes` and verifies signatures before modifying local user state.
- A `v1=` signature on `/api/sso/kysignon/sync` is a KyIdentity syncauth delivery and is handled by the API's installer directory route, not this client.
- PKCE with `S256` is enforced on all OAuth/OIDC authorization requests.
- ID tokens require provider signature, issuer, audience, expiry, and one-time nonce verification before claims are trusted.
- The private JWKS transport bounds input, refuses redirects and checks every
  RSA modulus at 2048 bits with verifier-matched envelope/case-sensitive JWK
  parsing. Initialize the provider/verifier under the discovery mutex and keep
  upstream cache/rotation and claim verification.
- `GODEBUG=fips140=on` requires direct HTTPS OIDC issuer/endpoints without URL
  credentials and refuses discovery/token redirects. Preserve caller trust
  roots; `docs/STRONG-CRYPTO.md` owns process/edge configuration and migration.
- OAuth discovery, authorization URLs, PKCE parameters, code exchange, and token verification are delegated to `golang.org/x/oauth2` and `coreos/go-oidc`; application code only maps verified claims.
- SAML assertion parsing is not implemented locally; metadata XML uses `encoding/xml` and no ACS route is exposed until a maintained SAML service-provider library is configured.
- Directory webhook timestamps are accepted only within five minutes; a role or status change ends the user's sessions (up or down; a name-only change keeps them), and so does a deactivation. The legacy body has no event ID and no `meta.version`, so a SHA-256 of the signed body is remembered until its timestamp window ends: a repeat of a delivery that applied is acknowledged without change, a repeat while the first is still applying (or while the set is full of live entries) is `ErrSyncBusy`, and a delivery that fails to apply is forgotten so the provider can retry. The set is in-memory and bounded. Deliveries apply one at a time; one older (by `timestamp`) than the newest recorded for the same subject (table `sso_sync_order`, which survives restarts and forgets entries older than the window) is acknowledged without change, so a delayed update cannot undo a later demotion or deactivation. At an equal timestamp a removal (deactivation, deletion or a non-active status, `DirectoryChange.Removal`) wins: it applies after a non-removal, and a non-removal after it is acknowledged without change; two of the same kind apply in arrival order. Each delivery is one `UserStore.ApplyDirectoryChange`: the order record, the profile write and the session deletion commit together or not at all, so a failure reaches the provider and its retry does the whole change. The profile write compares the role and status it read; a row that moved on meanwhile is `store.ErrConflict` and fails the delivery for a retry. Only `store.ErrNotFound` counts as an absent user on deactivation or deletion; any other lookup error fails the delivery so it is retried.
- `HandleSyncWebhook` errors are classified for the API: `ErrSyncRefused` (secret, signature, timestamp) answers 401, `ErrSyncInvalid` (malformed JSON) 400, `store.ErrAlreadyExists` (username of another account) 409, and anything else, including `ErrSyncBusy`, `store.ErrConflict` and database failures, 503 with `Retry-After: 5` and a fixed text; the reason is logged with the subject ID only (`internal/api/sso_handlers.go`). KyIdentity retries 503 without fencing; 400/409 are permanent for it.
- `VerifyLogoutToken` (`backchannel.go`) reuses the ID-token verifier, then requires
  `iat`, `sub` or `sid`, the back-channel logout event as a JSON object and no `nonce`;
  a present `typ` must be `logout+jwt`. Every failure is `ErrInvalidLogoutToken`.
  `IdentityClaims.SessionID` and `IssuedAt` carry the ID token `sid` and `iat` so sessions can be ended by them.
  Only KySignOn has a login route, so `sid` values come from one issuer.
- Provider-asserted roles pass through `RoleFor`: exactly `admin` grants admin, everything else is a viewer.
- A legacy sync delivery for an installer-owned identity (`store.InstallerUserKey`) only ends
  access: deactivation, deletion or a non-active status make it inactive; anything else is
  acknowledged without change.
- `BuildStepUpAuthURL` adds `max_age=0` and `prompt=login`; `IdentityClaims.AuthTime` is the
  ID token's `auth_time` (zero when absent).
- KyIdentity is the authority for an SSO user's role: every KySignOn callback applies `IdentityClaims.LocalRole` (`admin` or `kypulse.admin` in KyIdentity's per-app `roles` array means admin, otherwise viewer; without `roles` the legacy `role` through `RoleFor`; with neither the role is left unchanged, never demoted; a `roles` that is not an array of strings fails the sign-in) to an existing user that is not installer-owned (`store.InstallerUserKey`), ends all of that user's sessions before issuing the new one when it changes, and audits `auth.sso_role_changed`. Installer-owned identities keep the role the installer directory gave them (`internal/api/sso_handlers.go`).

- Before an upgrade, operators must assign the per-app `kypulse.admin` or `admin` role in KyIdentity and verify its ID-token claim; a present empty `roles` array is authoritative and demotes to viewer. `docs/OPERATIONS.md` owns the migration instructions.

## Verification
- `go test -v ./internal/sso/...` (`TestVerifyLogoutToken` holds one rejection case per logout-token rule)
- Repeat in configured mode: real key-size/casing regressions exercise both
  adapters with strong-key, cache and wrong-nonce controls.

## Child DOX Index
None.
