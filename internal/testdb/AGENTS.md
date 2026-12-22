# TestDB

## Purpose
Supplies tests with an isolated, empty database configuration so the same suite runs on either supported backend.

## Ownership
Owns test-only database provisioning and teardown. Never imported by production code.

## Local Contracts
- `Config(t *testing.T) config.DatabaseConfig` returns a SQLite temp file by default.
- With `KYPULSE_TEST_POSTGRES_DSN` set, it returns a Postgres config scoped to a per-caller schema, dropped on cleanup, with bounded pool limits (`MaxOpenConns: 5`, `MaxIdleConns: 1`), `SetMaxIdleConns(0)` on the admin handle, and a per-binary concurrency cap (4 active test schemas) so parallel tests do not exhaust Postgres `max_connections` or `max_locks_per_transaction`.
- `RefuseSessionDeletes(t, cfg)` installs a trigger that makes every `DELETE` from `sessions` fail until the returned function drops it, so a test can fail that step inside a store transaction on either backend.
- Test files must obtain database config here, never by hardcoding a driver, so CI can switch backends.

## Verification
- `go test ./...` (SQLite)
- `KYPULSE_TEST_POSTGRES_DSN=... go test -count=1 ./...` (PostgreSQL)

## Child DOX Index
None.
