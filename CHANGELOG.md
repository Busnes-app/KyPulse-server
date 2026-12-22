# Changelog

## 0.6.1 — pending

- **PostgreSQL: a stalled connection attempt no longer stalls the server for minutes.** Each attempt now gives up after 5 seconds unless `KYPULSE_DB_DSN` sets a non-zero `connect_timeout`. Before, one attempt that a database or router accepted and never answered held every request waiting for a connection until TCP gave up, about two minutes. A server slower than 5 seconds to accept a connection now fails that attempt; set `connect_timeout` (seconds) in the DSN to allow longer; with several hosts in the DSN the limit applies to each host in turn. SQLite installs are unaffected.

- **A failed session lookup no longer reads as signed out.** When the database cannot answer, routes that need a session, `/api/auth/me` and `/api/settings` answer 503 (`"code":"unavailable"`, `Retry-After: 5`) instead of 401 or `{"authenticated":false}`, and the web app shows "temporarily unavailable" with a Try again button instead of the sign-in form. 401 now means only a missing or expired session; API clients should retry a 503 and keep the session. A sign-out the server could not complete also answers 503 (it was 500) and keeps the cookies, so the session is still live and a retry ends it.
- **Sign-out ends every session it is shown.** A request carrying both a Bearer token and a session cookie of different sessions now ends both, in one statement; before, only the Bearer session ended while the other's cookie was cleared. A browser that lost its CSRF cookie is no longer stuck signed in: `GET /api/auth/me` issues the cookie again and the web app retries the sign-out once. A failed delete of an inactive account's session is now logged. A sign-out answered 401 shows the sign-in page only when `/api/auth/me` then says `authenticated:false`.

- **The image is distroless** (`gcr.io/distroless/static-debian12`). It has no shell, `cat`,
  `rm` or `wget`, so `docker compose exec app sh` (or `cat`) no longer works: read the first
  admin password with `docker cp kypulse:/app/data/initial-admin-password - | tar -xO`
  ([Running](docs/RUNNING.md#quick-start)). `/app/kypulse healthcheck` checks `/healthz` and is
  the image's `HEALTHCHECK`, with the same timings. A Compose file or orchestrator that runs
  `wget` against this image must change to `["CMD", "/app/kypulse", "healthcheck"]`, and only
  together with the image: an older image does not know `healthcheck`. The uid and gid (10001),
  paths, volumes, ports and environment are unchanged, and existing data opens as before.

- **Removing someone in KyIdentity now ends their access here at once, also when a sign-in created their account.** Directory deliveries only reached the accounts the installer set up; for everyone else KyPulse refused them, and the account and its sessions stayed active until they expired. Now an unassigned, deactivated or deleted person becomes inactive and is signed out, on every account of theirs, and can sign in again once KyIdentity assigns them again. An administrator who loses the role becomes a viewer and is signed out; becoming administrator still takes a new sign-in. The removal of a person without an account is acknowledged instead of refused. This needs a KyIdentity connector for KyPulse that signs with `KYPULSE_KYSIGNON_HMAC_SECRET`; use Resync in KyIdentity once after the update to apply removals that were refused before.
- **A directory delivery the database could not confirm is retried, not dropped.** When the database could not report whether the account row was updated, KyPulse answered the delivery 422 as refused and KyIdentity stopped sending it, which could lose a deactivation. It now answers 503 with nothing changed, and KyIdentity's retry applies it. 422 stays for a delivery that was read and refused.
- **The old KySignOn directory webhook format is retired; KyIdentity 0.4.0 or later is required for directory changes.** A delivery to `/api/sso/kysignon/sync` signed the old way (`hex(HMAC-SHA256(body))`, a flat body with no revision) now answers 410 with "Update KyIdentity to 0.4.0 or later" (`"code":"directory_format_retired"`) and changes nothing; a request with no signature or one in neither format answers 401, as `/api/installer/directory` does. Neither reads the body, and the `directory_legacy_refused` warning is logged at most once an hour per process with the number refused since the previous line. No released KyIdentity sends that format; KyIdentity 0.4.0 and later sign with syncauth v1 (`v1=`), which this route and `/api/installer/directory` keep accepting. `KYPULSE_KYSIGNON_HMAC_SECRET` is unchanged: it is the directory secret those deliveries are verified with. The `sso_sync_order` table stays in the database, unused.

- The bundled PostgreSQL (`--profile postgres`) moves from 17 to 18 (`18.7`, pinned by digest), in a new `postgres` volume. The next `up` dumps the 17 `pgdata` volume once and restores it into 18; `pgdata` is kept for rollback, and removing it is the operator's choice. It needs about twice the 17 data in free disk. Read [PostgreSQL 17 to 18](docs/CONFIGURATION.md#postgresql-17-to-18) before upgrading.

- After a rollback to 17 that ran 17 again, the next `up` refuses to start the older 18 and says how to move 17 again or keep 18 (shared upgrade script, kit v4). The check still holds after `upgrade-from-17` is removed.

- Keep SQLite `v1.62.0` with its upstream-required libc `v1.80.1` and memory `v1.12.1`; defer independent updates of those runtime dependencies.

- Prepare application version `0.6.1` (from `0.6.0`) for the compatible dependency refresh. Rebuild or install the updated application; this version bump requires no additional data, account, key or configuration migration.
