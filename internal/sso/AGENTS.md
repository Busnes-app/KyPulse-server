# SSO

## Purpose
Provides unified Single Sign-On federation for KySignOn, Generic OpenID Connect (Google, Microsoft Entra ID, Okta, Keycloak), and SAML 2.0 Service Provider (SP).

## Ownership
Owns the application adapters around OAuth/OIDC login, back-channel logout and SAML metadata publication. Directory deliveries are not this package's: KyIdentity's syncauth v1 suite directory is the API's installer directory route.

## Local Contracts
- The pre-release KySignOn directory webhook (hex HMAC of a flat body, no revision) is retired; no released KyIdentity (0.4.0 and later) sends it. Do not reintroduce a directory handler here.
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
- `VerifyLogoutToken` (`backchannel.go`) reuses the ID-token verifier, then requires
  `iat`, `sub` or `sid`, the back-channel logout event as a JSON object and no `nonce`;
  a present `typ` must be `logout+jwt`. Every failure is `ErrInvalidLogoutToken`.
  `IdentityClaims.SessionID` and `IssuedAt` carry the ID token `sid` and `iat` so sessions can be ended by them.
  Only KySignOn has a login route, so `sid` values come from one issuer.
- Provider-asserted roles pass through `RoleFor`: exactly `admin` grants admin, everything else is a viewer.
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
