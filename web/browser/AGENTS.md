# Browser regressions

## Purpose

Exercise the built embedded frontend through Chromium with the real Go server and CSP.

## Ownership

This directory owns test setup, disposable server launch and UI assertions. The parent owns Playwright configuration and CI wiring.

## Local Contracts

- Never reuse a development or production server. `fixture.mjs` and `server.mjs` launch one compiled `.browser/server` per project worker on an ephemeral loopback port with a minimal environment (`PUSH_RELAY_URL=`/`APNS_RELAY_URL=` cleared) and an owned temporary data directory, running the four viewport/scheme projects in parallel and removing each directory on exit.
- Use loopback only, with `KYPULSE_APP_URL` matching the test origin. Bootstrap credentials are disposable test values, not deployment defaults.
- `server.mjs` sets `KYPULSE_ALERT_ALLOW_HTTP=true` because the fake webhook in `monitor.spec.mjs` is plain HTTP. It also enables `KYPULSE_KYYARD_ALLOW_HTTP` for the owned fake KyYard in `logs.spec.mjs`; these are test-only relaxations.
- Test light/dark at 390px and 1280px, using real authentication and API state. Do not disable service workers, relax CSP/CSRF, or substitute mocked responses.
- Screenshots and failure traces live in ignored `test-results/` and CI artifacts, not production assets.
- `monitor.spec.mjs` runs its own fake health/webhook server on `0.0.0.0` and targets it by the
  host's private IPv4, because the egress guard refuses loopback; it skips when no such
  interface exists.


- `server.mjs` initializes disposable admin/viewer accounts before starting HTTP. The
  viewer starts from the existing CLI password-hash path, then native `node:sqlite` lowers
  its role and clears its initial-password flag in this owned test database only.
- `logs.spec.mjs` pairs a bound source, ingests sample log/audit lines through real routes,
  exercises native filter disclosure by keyboard, applied-filter indication and field/result preservation across close/reopen, filters/pagination, offline retry, safe text, bursts, recent app lines and
  revocation, then signs in as the real viewer to assert deep-link/API/detail denial.
  It exercises live KyYard collection status in Logs/Activity/Settings against a private-interface fake upstream with a legacy audit array, and unpairs/deletes its watched target on exit and preserves the webhook form's exact URL selector.
  Each case extracts the displayed sender origin and passes it to the real Go `Pair`
  preflight via `TestPairScreenCommandOrigin`; the transport is fake, so this checks URL
  compatibility without claiming TLS/network reachability from the browser runner.

## Work Guidance

Owned fake HTTP servers close all remaining connections during teardown, after workflow assertions and API cleanup; pooled or incomplete requests must not hold the server-close callback open.

Prefer browser-native behavior and assertions over screenshot-only checks. A passing suite covers these workflows, not every page or a complete accessibility audit.
- Pixel contrast sampling scrolls the real control into view before reading its screenshot bounds; controls may appear below the initial viewport.
- `nav.spec.mjs` delays the real font response in a fresh authenticated context to prove the active phone tab remains fully visible after font metrics settle; normal service-worker/CSP/CSRF behavior remains enabled. Its desktop-to-phone regression keeps the active Backup item visible while retaining focus and page scroll.

## Verification

Run `npm run test:browser` from `web/` after rebuilding the embedded frontend and server as documented in the parent.

## Child DOX Index

None.
