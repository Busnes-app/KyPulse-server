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

- A KySignOn directory delivery now saves its delivery order, the profile change and the end of the user's sessions in one transaction. If any part fails, nothing is saved and the delivery fails, so the provider's retry makes the whole change. A role change in either direction, or a deactivation, ends the user's sessions. A change to name or email only keeps them. A delivery KyPulse cannot apply now (database failure, a concurrent change, or the same delivery still being applied) answers 503 with `Retry-After: 5` and a fixed text, so the provider retries it; before, it answered 401 with the database error. 401 now means only a bad secret, signature or timestamp; a malformed body answers 400 and a username that belongs to another account 409. A repeat of a delivery that already applied is acknowledged. A deactivation and an update with the same timestamp now leave the account deactivated in either arrival order (database migration 16).

- The bundled PostgreSQL (`--profile postgres`) moves from 17 to 18 (`18.7`, pinned by digest), in a new `postgres` volume. The next `up` dumps the 17 `pgdata` volume once and restores it into 18; `pgdata` is kept for rollback, and removing it is the operator's choice. It needs about twice the 17 data in free disk. Read [PostgreSQL 17 to 18](docs/CONFIGURATION.md#postgresql-17-to-18) before upgrading.

- After a rollback to 17 that ran 17 again, the next `up` refuses to start the older 18 and says how to move 17 again or keep 18 (shared upgrade script, kit v4). The check still holds after `upgrade-from-17` is removed.

- Keep SQLite `v1.62.0` with its upstream-required libc `v1.80.1` and memory `v1.12.1`; defer independent updates of those runtime dependencies.

- Prepare application version `0.6.1` (from `0.6.0`) for the compatible dependency refresh. Rebuild or install the updated application; this version bump requires no additional data, account, key or configuration migration.
