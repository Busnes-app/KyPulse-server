# Container-local installer setup

Run `kypulse apply-setup --capabilities` to discover the source interface.
`apply-setup --file /absolute/private/bundle.json [--check]` uses the shared
`ky.product-setup/1` envelope from ky-primitives/applysetup. The CLI talks to
`<KYPULSE_DATA_DIR>/installer/setup.sock`; the active server owns this private
socket, so inspection never opens/migrates a separate database or generates keys.
The socket opens only when the data directory and its ancestors are private (group- or
world-writable ones are refused); otherwise the server runs with installer setup off and logs
`installer_setup_off`. `chmod 700` the data directory and restart.
The CLI reports a refusal only as "setup refused; check product configuration locally"; the
server logs the reason as `installer_setup_refused`.
The shared package must be released before a standalone product release can consume it.

In the Compose install the binary is `/app/kypulse` and runs as uid 10001, so the bundle and
every file it names must be readable by that uid inside the container (a mounted path):

```sh
docker compose exec app /app/kypulse apply-setup --file /app/data/<bundle>.json
```

`--check` verifies a bundle that was already applied: any absent configuration, identity,
monitoring target or source is an error. It is not a dry run; run it after apply.

The SSO section names HTTPS `issuerUrl`, `clientId`, `clientSecretFile`, the exact
`redirectUri` (`KYPULSE_APP_URL/api/sso/kysignon/callback`) and `directorySecretFile`.
Register `KYPULSE_APP_URL/api/sso/kysignon/backchannel-logout` as the client's back-channel
logout URI in KyIdentity, so signing out there, or an administrator ending the login, ends the
session here too; without it the session lasts until it expires.
Every credential is an absolute private runtime-owned regular file on the target.
Generic OIDC/SAML or differing existing KyIdentity settings are refused. A new
installer configuration disables the default auto-provisioning; explicit existing
configuration is preserved and conflicts require operator resolution.

`admins` and `everyday` contain exact issuer/subject/username/email bindings.
Only absent identities are created, with administrator and viewer roles respectively,
without local passwords. Existing names/subjects cannot be adopted. Configuration,
accounts and ownership commit together with one keyed audit-chain event. Inactive or
role-drifted identities require explicit resolution; rerun never reactivates them (an assigned
directory revision does, below).

KyIdentity's `suiteWebhook` connector delivers offboarding to `POST /api/installer/directory`
(`/api/sso/kysignon/sync` also accepts it). Deliveries must carry a ky-primitives `syncauth` v1
signature under the `directorySecretFile` key and a SCIM user whose `meta.version` is the
sender's revision. The last applied revision of each person is fenced per pairing, so a stale or
conflicting delivery is refused (422) and a retry of the applied one is a no-op;
`user.mfa_reset` is acknowledged without change. An identity that is unassigned
(`active:false`), deactivated, deleted, or an administrator no longer holding `kypulse.admin`
(or the global `admin` role) becomes inactive, and its sessions and pending MFA challenges end in
the same transaction. A later assigned revision restores sign-in; for an administrator only one that
names that role. A delivery without `roles` does not say whether they still hold it, so it leaves an
assigned administrator as they are, active or inactive. The role of an installer-owned
identity never changes through the directory, so a viewer is never promoted.

Accounts a KyIdentity sign-in created follow the same deliveries, matched by subject only (each
subject has [one account](RUNNING.md)). They differ in one point: an
administrator who loses the role becomes a viewer and is signed out, instead of inactive. A
delivery never grants administrator; the next sign-in does. The removal of a person KyPulse has no
account for is acknowledged (204) and kept: like an inactive account, they cannot sign in (403) and
no account is created, however long ago the removal was, until KyIdentity assigns them again. If
they should have access and are refused, use Resync on the connector in KyIdentity, or set the
connector up again if there is none any more; KyPulse itself has no way to lift it. The record
holds a hash of the person's subject and the time. The
assignment of such a person is acknowledged when sign-in creates accounts
(`KYPULSE_SSO_AUTO_PROVISION`) and refused (422) when it does not, because they could not sign in.
Deliveries reach these accounts only if KyIdentity has a connector for KyPulse, signing with
`KYPULSE_KYSIGNON_HMAC_SECRET`.

The signing secret identifies the pairing. KyIdentity makes a new one each time KyPulse is paired;
set it here and restart. From then on the new pairing counts its own revisions from 1, and
deliveries of the earlier pairing fail the signature check (401).

A sign-in that is under way when a delivery arrives does not bring back what it took. After a
removal it is refused, even if the person has been assigned again meanwhile (401); after a
delivery without the administrator role it signs in as a viewer. The person signs in again to get
what KyIdentity says now. A sign-in must be finished within five minutes. Both are measured by the
database's clock, so the clocks of KyPulse's hosts and of KyIdentity do not matter here.

Earlier versions kept one revision per installer-owned identity, whatever the pairing, so stop every
running instance before you start this version ([Running](RUNNING.md)). Its first start takes
those revisions over for the pairing in effect. Pair KyPulse again only after that start.

The pre-release KySignOn format (`hex(HMAC-SHA256(body))` in
`X-KySignOn-Signature`, no revision) is retired: `/api/sso/kysignon/sync` answers it 410
`directory_format_retired` and changes nothing; any other non-`v1=` signature, or none, is 401. KyIdentity 0.4.0 and later send syncauth v1. A delivery the database could not confirm is answered 503 with nothing changed, so KyIdentity retries it.

The application is a monitoring/control product; administrator access does not grant
ordinary mail, notes, drive or vault content access in other products.

The backup section currently supports directory, retention and default interval.
A recovery pairing section is refused before writes; use the protected product backup
interface until its installer path is implemented. KyYard enrollment,
suite identity-client/group composition and independent restore
acceptance remain open gates.

The product-specific `monitoring` extension creates explicitly owned targets and sources:

```json
"monitoring": {
  "targets": [{"key":"identity","name":"KyIdentity","url":"https://identity.example/healthz","intervalSec":30}],
  "sources": [{"key":"offboard","name":"offboard","target":"identity","tokenFile":"/data/installer/offboard-source.token","offboardingAlerts":true}]
}
```

Use at most 32 targets and 32 sources, with stable keys and distinct names. A source's
`target` refers to a target key in this bundle. URLs use the native health egress policy;
LAN destinations and HTTP are supported, while loopback/link-local and the product's own
configured origin are refused. The source token must already exist in a protected
runtime-owned file as 32 bytes encoded in lowercase hex; generate it once on its target
and retain it through resume. SSO/source credentials must differ. Only its hash enters the
native source table; reports and ownership definitions contain no token. Pairing-code
claim is unnecessary for this explicitly authorized container-local setup path.

Targets/sources, accounts, ownership and one keyed setup audit commit together. Foreign
names or token hashes, different installation ownership, edited definitions, missing/drifted
owned targets or revoked sources are refused without adoption, regrant or data deletion.
Omitting an installed object preserves it. Reports include `configuration` objects named
`monitoring.target.<key>` and `monitoring.source.<key>` with their native IDs. Check is
read-only; resume preserves poll/silence and ingestion receipt state. Monitoring rows are
live immediately and require no restart. An `offboardingAlerts:true` source advertises the
native alert capability and produces failures through the existing ingestion/monitor path.
Workstation-side guided token distribution and full suite composition remain release gates.
Active installer source tokens now travel inside the sealed SQLite capsule's private
`config/installer-source-credentials.json` member. Collection verifies protected file contents
against the same database snapshot; missing or changed tokens refuse backup. Restore drills
check all active source bindings and token hashes. Revoked sources are not reactivated and
require no token file. The member records original target paths for explicit restoration;
extraction stays inside the private restore directory. Placement back on product and bridge
targets, including bridge receipt state, remains an end-to-end suite restore gate.
The KyIdentity client and directory webhook secrets the installer configuration names travel
the same way, in `config/installer-sso-credentials.json`, bound to that configuration by path
and SHA-256; a missing secret file refuses backup and the drill fails without the member.

Applying stages immutable configuration and reports `activation: restart` until observed
live. `apply-setup --restart` requests graceful shutdown; the workload controller must
restart the product. KyQuickStart waits for a present-only live check before success.
Secrets remain in target files, including through restart and resume. Public
`GET /api/installer/network` reports only `clientIp`, `proxyHeadersTrusted` and `scheme`
for the edge verifier; cached suite `/healthz` remains unchanged.

Verify with `go test -race ./internal/store ./internal/config ./internal/api ./internal/auth ./cmd/server`
in the explicit development Go workspace. Tests cover ownership/conflict rollback, the
keyed audit chain, atomic monitoring ownership/source enrollment, actual private IPC activation, real administrator/viewer authorization
and signed directory revocation (syncauth v1; the retired legacy format is refused). Source implementation is not a published or deployed suite.
