# Running

[Product overview](../README.md) · [Standalone installation](../INSTALL.md)

Commands and unlinked file paths below are relative to the repository root.

## Quick start

```sh
mkdir -p data backups secrets && sudo chown 10001:10001 data backups secrets && sudo chmod 700 data
docker compose up -d
docker cp kypulse:/app/data/initial-admin-password - | tar -xO   # the generated admin password
```

The container runs as uid 10001 on a read-only root filesystem with every capability
dropped, so the three directories must belong to that uid; Docker would otherwise create them
owned by root and the server refuses to start with `permission denied`. Without root, use
named volumes instead (below).

On an empty database the server creates the `admin` account and writes its generated
password to `/app/data/initial-admin-password` (`data/initial-admin-password` on the host,
mode 0600, owned by uid 10001). The log names only that file (event
`initial_admin_password_file`), never the password. If the file cannot be written the server
refuses to start; a file left by a start that stopped before creating the account is reused.
Open <http://localhost:8080>, sign in as `admin` with that password, replace it when asked,
then delete the file (`sudo rm data/initial-admin-password`; with named volumes,
`docker run --rm --volumes-from kypulse --user 10001:10001 alpine rm /app/data/initial-admin-password`). The image
has no shell, `cat` or `rm`, so `docker compose exec app cat ...` does not work. To set a new
one later, run
`docker compose exec app /app/kypulse init-admin -password '<at least 12 characters>'`. Set
`KYPULSE_ADMIN_PASSWORD` in `.env` before the first start to choose it instead; it is read only
while the database has no users and stays visible in `docker inspect`, so remove it
afterwards. Compose runs in `KYPULSE_ENV=production`, so session cookies are `Secure`: a
browser on the same machine can use `http://localhost`, anyone else needs KyPulse behind a TLS
proxy with `KYPULSE_APP_URL=https://...` and `KYPULSE_TRUSTED_PROXIES` (the proxy's own
address) in `.env`.

Compose publishes port 8080 on `127.0.0.1` only. A proxy on the same host reaches it there;
set `KYPULSE_BIND` in `.env` to publish on another address (`0.0.0.0` for every interface).

### Without root: named volumes

Compose reads `docker-compose.override.yml` beside it automatically (unless `COMPOSE_FILE` is
set in `.env`; then add it to that chain). This one replaces the three bind mounts:

```yaml
services:
  app:
    volumes:
      - kypulse-data:/app/data
      - kypulse-backups:/app/backups
      - kypulse-secrets:/app/secrets
volumes:
  kypulse-data:
  kypulse-backups:
  kypulse-secrets:
```

A new named volume takes its owner (uid 10001, mode 700) from the image, so skip the
`mkdir`/`chown` line and run `docker compose up -d`. Back up the volumes, not `./data`;
[docs/RESTORE.md](RESTORE.md) is written for the bind mount, so adapt its host-path steps
to the volume.

### Upgrading to directory offboarding: stop every instance first

Stop every running KyPulse instance on the database before you start the new version; do not
update them one after the other. The old and the new version record the last directory change
from KyIdentity in different places, so side by side one could give back access the other took
away. The first start of the new version takes the old record over and remembers which pairing with
KyIdentity it belongs to, so pair KyPulse again only after that first start.

If an older instance is still running, the new version answers that person's directory changes
503 and logs `directory_older_version_running`. KyIdentity repeats them. Stop the older instance and
restart the new version. Then use Resync on the connector in KyIdentity, in case the older instance
applied an outdated change.

### Upgrading: port 8080 now on loopback

Compose used to publish `8080` on every interface. It now binds `127.0.0.1` unless
`KYPULSE_BIND` is set. If a proxy on another host, or clients on the LAN, reached KyPulse
directly on `:8080`, set `KYPULSE_BIND=0.0.0.0` in `.env` to restore the old behaviour, or
better, put a TLS proxy in front.

### Upgrading to back-channel logout: KySignOn users sign in again

The first start of a release with KySignOn back-channel logout signs out every KySignOn
session, once. Those sessions were issued without the KySignOn login ID that a logout names,
so signing out of KyIdentity could never end them. Local password sessions are kept. Users
just sign in again; later starts sign no one out.

### Upgrading to a non-root container

Images before this change ran as root, so an existing `./data` and `./backups` are root-owned
and the new image cannot open them. Once, before `docker compose up -d`:

```sh
docker compose down
mkdir -p secrets && sudo chown -R 10001:10001 data backups secrets
```

Then move the audit key out of the database directory (next section).

### Audit key

The audit key signs the audit hash chain. Next to `kypulse.db`, anyone who can rewrite the
database can also re-sign the chain, so Compose keeps it in `./secrets`
(`KYPULSE_AUDIT_KEY_FILE=/app/secrets/audit.key`). An existing `data/audit.key` is still used
while `secrets/audit.key` does not exist, and every start then logs `audit_key_beside_db`.
Move it once, with the server stopped:

```sh
docker compose down && sudo mv -n data/audit.key secrets/audit.key && docker compose up -d
```

After the first start you may mount `./secrets` read-only (`./secrets:/app/secrets:ro`); a
fresh install needs it writable once to mint the key. Back `./secrets` up with `./data`.

Usernames are unique regardless of case. An older install may hold two accounts whose names
differ only in case (`admin` and `Admin`); each start then logs `username_case_clash` with
both names, renames nothing, and refuses any new case variant. Rename or remove one of them
and restart: the start after that adds the case-insensitive unique index.

A KyIdentity person has one account. An older install may hold several for the same person; the
first start after the update settles them and deletes none. The account the installer set up
stays, otherwise the oldest; the others become inactive, are signed out and are no longer linked
to KyIdentity. If one of them was already inactive, the one that stays is inactive too, until
KyIdentity assigns the person again (use Resync there). Each case is one `sso.duplicate_settled`
entry in the audit trail, with the account IDs. If "Email through KyPost" sends from an account
that was given up, its status shows `owner_unavailable`: choose the owner again.

Watch KyPulse's own `GET /healthz` from outside. KyPulse does not monitor itself.
