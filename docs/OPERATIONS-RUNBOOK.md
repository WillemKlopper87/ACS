# Operations runbook

Procedures for running the ACS in production (audit P3.2). Pair with the
root [README](../README.md) for architecture and secrets,
[COMPATIBILITY.md](COMPATIBILITY.md) for the per-firmware support contract,
and [FIELD-CPE-VALIDATION.md](FIELD-CPE-VALIDATION.md) for physical-device
qualification.

## Rolling upgrade

1. `git pull` / fetch the release; read migration files newer than the
   running version (`backend/internal/store/migrations/`). All are
   forward-only and applied under an advisory lock with checksums, so
   replicas can't race and edited history fails loudly.
2. `scripts/backup.sh` (below) before any upgrade that adds migrations.
3. Apply migrations ahead of the fleet: `ACS_POSTGRES_DSN=... go run ./cmd/migrate`
   (or let the first new replica do it — the lock serializes either way).
   With per-service database logins (below) this step is not optional:
   no service can change the schema, and `cmd/acs` refuses to start until
   `cmd/migrate` has run. `scripts/start.sh` runs it on every start.
4. Restart services one at a time; each HTTP service drains in-flight work
   on SIGTERM. Recommended order: `bssadapter` → `api` → `uspc` → `acs`.
   The USP controller is now a first-class deployed service; do not omit it
   from a release restart. CPE sessions cut mid-flight are safe: leases
   expire and the reaper requeues the job.
5. Verify the complete control plane with `scripts/healthcheck.sh`. At a
   minimum this covers API `:8080/readyz`, CWMP `:7547/readyz`, BSS/TMF
   `:8090/readyz`, USP `:8092/readyz`, plus the frontend/monitoring stack
   unless explicitly skipped by the deployment profile. Then watch
   `acs_jobs_stale_leases` and the `ServiceDown` alert stay quiet.
6. Rollback = redeploy the previous binaries. Schema rollback does not
   exist (forward-only): if a migration must be undone, restore from
   backup (below) and accept the RPO window, or write a new forward
   migration that reverses the change.

## Real-CPE field preflight

Before pointing hardware at a release candidate, run:

```bash
./scripts/field-preflight.sh
```

The preflight records the exact commit, rejects a dirty worktree by default,
checks credential-file permissions, rejects directly exposed BSS/USP
management binds, calls the same whole-stack readiness check used by CI, and
requires an explicit `ACS_FIELD_TEST_ACK=1` when plaintext USP is deliberately
used on an isolated lab network.

A passing preflight proves the test environment is reproducible and healthy;
it does **not** prove a CPE/firmware is compatible. Record device firmware,
capture IDs and job command keys using `docs/FIELD-CPE-VALIDATION.md`.

## First-contact CPE troubleshooting

Use captures to separate the failure stages instead of changing several
compatibility settings at once:

1. For a CPE that has never successfully onboarded, start a **CWMP remote-IP
   capture** before reproducing the problem. An `AuthenticationFailure`
   event proves the request reached the HTTP/CWMP handler even though the
   device did not authenticate. An `Inform` proves authentication and CWMP
   session startup both succeeded.
2. Optional host-side reachability probe: set
   `ACS_ONBOARDING_LISTENER=once` on `cmd/acs`. It logs incoming POST
   reachability on the normal CWMP endpoint and disables itself after the
   first successful Inform. It **does not bypass authentication** and should
   be treated as temporary troubleshooting telemetry, not a second ACS
   endpoint.
3. Once Inform succeeds, run parameter discovery before writes. Confirm the
   actual `Device.` or `InternetGatewayDevice.` root and vendor-extension
   paths.
4. Test Connection Request and require a subsequent Event 6
   `CONNECTION REQUEST` Inform. Only after that should NAT/STUN/Annex G be
   diagnosed.
5. Preserve the bounded, redacted capture when a new valid vendor SOAP/auth
   or fault shape is found, and turn it into a sanitized regression fixture.

### Huawei-specific rules

Huawei firmware families vary significantly; do not create one global
"Huawei compatibility mode".

- **N5368X / 5G CPE**: keep Connection Request authentication on
  Digest-SHA256. ACS supports SHA-256 in both CPE→ACS and ACS→CPE directions.
  If the device reaches ACS but stops/loops after the first 401, capture that
  behavior first. In an isolated test deployment, try
  `ACS_DIGEST_ALGORITHMS=SHA-256` to reduce the challenge to one minimal
  Digest line before considering Basic authentication.
- **EchoLife / TR-098**: discover writability before Wi-Fi writes. Several
  firmwares advertise `WLANConfiguration.{i}.KeyPassphrase` but reject a
  write; use a discovered writable `PreSharedKey.1.KeyPassphrase` path when
  present.
- A 9005 fault is a path/model mismatch until proved otherwise: rediscover
  the parameter tree and record the exact firmware before adding a vendor
  mapping.
- Do not lower TLS or enable Basic fleet-wide because one Huawei build needs
  it. Isolate the affected test profile and capture evidence for the exact
  model/firmware.

## Subscriber lifecycle and personal data

What an operator does when a customer leaves, swaps a router or moves, and
what the ACS keeps afterwards. The mechanics are in `docs/ONBOARDING.md`
("After service"); this is the operating view. Subscriber names and addresses
are personal information (POPIA): the console masks them, and showing them is
a recorded action.

**Who can do what**

| Action | Needs |
|---|---|
| Find a subscriber (the *Find a subscriber* box on Devices → Inventory) | any role; results are limited to the operator's customers |
| Show a masked name or address (*Show details* on a device's Ownership page) | any role that can open the device; recorded |
| End service, swap device, change site, change plan | `tenancy.manage` (manager by default) |
| Set a subscriber name the BSS did not send, set or clear VIP | `subscriber.manage` (manager by default; NOC and read-only do not have it) |
| Factory reset when ending service | also `devices.write` and `credential.manage` |

**Procedures** (Devices → Onboarding → *In service*, one row per sale)

- *Customer leaves, router returned:* **End service**, reason `return`. The sale
  becomes `ENDED`, the account mapping ends, and the device returns to the
  unassigned pool (no customer, site, nickname or location). Tick *factory
  reset* only if the unit will be redeployed: it opens a 24-hour window for the
  reset unit to connect with the bootstrap credential.
- *Faulty or upgraded router:* **Swap device**, reason `rma` or `upgrade`, with
  the replacement serial. The subscriber is kept and a new planned sale waits
  for the replacement, which is mapped to the account when it connects. Two
  events are published (`ENDED` for the old sale, `PLANNED` for the new one).
- *Customer moves:* **Change site**. *New plan:* **Change plan**; a plan that
  writes configuration sends the sale back to `DISCOVERED` until the router
  next checks in.
- *A mapping made by mistake:* BSS / NaaS, the account's mapping, **Remove** (it asks for a reason). This ends
  the mapping only; it does not end a sale or release the device.
- A TMF641 delete from the BSS ends the account mapping and leaves the sale
  `IN_SERVICE`; only an operator ends a sale in service.

**What is kept, and for how long**

- When an account has no device left after *End service*, its subscriber
  profile (name, VIP) moves to the `account_profile_archive` table and is
  deleted `ACS_RETENTION_SUBSCRIBER_ARCHIVE_DAYS` later (default 1095, three
  years), by the retention worker in cmd/api. *Keep subscriber* skips the
  archive. A swap archives nothing.
- Setting that variable to `0` turns the pruning off, which keeps archived
  profiles for ever. Do not do that without a documented lawful reason.
- Audit records are kept `ACS_RETENTION_AUDIT_LOG_DAYS` (default 365).

**Audit trail** (Records → Audit Log)

| Action | Recorded when |
|---|---|
| `SubscriberLookup` | a subscriber search. It keeps the search text the operator typed, whether a personal match occurred, and the number of results, so the audit log can itself contain a name that was searched for |
| `SubscriberDetailsRevealed` | *Show details* on a device: who, which device, which account |
| `AccountProfileChanged` | a name or VIP edit, by an operator or the BSS |
| `OnboardingEnded`, `OnboardingDeviceSwapped`, `OnboardingSiteChanged`, `OnboardingPlanChanged` | the lifecycle actions above |
| `BSSMappingUnassignedByAdmin` | a mapping removed in the console |

Never copy subscriber names, addresses or SIM identifiers into tickets, chat or
exports. The full IMSI, ICCID, MSISDN, IMEI and EID are shown only through the
audited superadmin reveal; the SIM PIN is never returned.

**Erasure requests.** Archived profiles are deleted by the retention worker.
To erase one sooner, end the service without *Keep subscriber* and note the
date, since a restore (below) can bring back data deleted after the backup was
taken.

## Backup and restore (RPO/RTO)

- **Backup**: `ACS_POSTGRES_DSN=... scripts/backup.sh /backups` — a PostgreSQL
  custom-format dump plus the firmware/upload stores in one checksummed
  tarball. For the repository's standard Compose PostgreSQL deployment the
  script uses the running database container's matching `pg_dump`, avoiding
  host-client/server major-version mismatches. Set `ACS_DB_CLIENT_MODE=local`
  for an external database where a compatible host client is managed
  separately. Cron the backup; the cadence *is* your RPO (hourly cron ⇒ ≤1 h
  of lost writes).
  With `ACS_OBJECT_STORE=s3` skip the file stores: use bucket versioning
  and lifecycle rules instead, and back up only the database.
- **Backups are sensitive.** A backup is the whole database: two-step
  sign-in secrets, password-reset tokens, device credentials and full
  subscriber identifiers (IMSI/ICCID). The script always writes it
  owner-only (umask 077, file `0600`, backup directory `0700`, and it
  tightens older `acs-backup-*` files it finds there). Encrypt it too:
  1. On a machine that is **not** the ACS host, `age-keygen -o acs-backup.key`
     (`apt-get install age`). Keep `acs-backup.key` offline (password
     manager or offline media); it prints the public key `age1...`.
  2. On the ACS host, `sudo apt-get install -y age` and set
     `ACS_BACKUP_AGE_RECIPIENT=age1...` in the backup cron job's
     environment (several keys may be given, space-separated). The public
     key is not a secret.
  3. Backups are then `acs-backup-<stamp>.tar.gz.age`; the private key is
     never on the host, so a stolen backup or host disk does not expose it.
  Without `ACS_BACKUP_AGE_RECIPIENT` the script still writes a `0600`
  `.tar.gz` and prints a `WARNING ... NOT encrypted` line, so an existing
  cron job keeps working. If the variable is set but `age` is missing the
  backup fails rather than silently writing plaintext. Copies moved off
  the host (S3, scp) should be the `.age` file.
- **Restore**: `ACS_POSTGRES_DSN=... scripts/restore.sh <tarball>` —
  for a `.age` backup also set `ACS_BACKUP_AGE_IDENTITY=/path/to/acs-backup.key`
  (copy the key to the host for the restore only, then `shred -u` it).
  Destructive on the target schema; services started afterwards apply any
  newer migrations automatically (with per-service database logins, run
  `cmd/migrate` first: see that section). The archive records logical firmware and
  upload store names, so a restore can target custom storage roots.
  A restore also brings back anything deleted after the backup was taken,
  including subscriber profiles (`account_profile_archive`) erased on request:
  keep a dated list of erasure requests and apply it again after a restore.
- **Drill (do this before you need it)**: restore the latest backup into
  a staging database quarterly, time it, and record it here. The `field-rc`
  workflow also performs a destructive database + file-store rehearsal on
  every candidate/main change.

| Date | Backup size | Restore time (RTO observed) | Verified by |
|---|---|---|---|
| — | — | — | no physical/staging drill recorded yet; CI rehearsal is automated |

## Smaller hardening changes (findings O4, O8 to O14)

- **Remote shell and device web GUI tickets** are for one device and one
  purpose. Nothing to do; a console older than the API cannot open either
  until it is reloaded.
- **Webhooks.** A new signing secret must be 32 characters or more. In
  the production profile a new `http://` target is refused; existing
  ones keep delivering, so list them and move them to `https`:
  `select id, target_url from webhook_subscriptions where target_url like 'http://%'`.
  With `ACS_BSS_SECRET_KEY` set on the adapter, signing secrets are stored
  encrypted, and those already stored are encrypted the next time the
  adapter starts (the log says how many). Set the same key on the API.
  **Do not lose or change that key**: deliveries for sealed subscriptions
  then fail with "the signing secret could not be opened" until each
  subscription's secret is rotated.
- **`/metrics`** needs a bearer token in the production profile
  (`ACS_METRICS_TOKEN`, 32 characters or more): the services refuse to
  start without it. `scripts/gen-production-env.sh` writes one to the
  secrets file (and keeps it on later runs), and `scripts/start.sh`
  renders the Prometheus configuration with it
  (`infra/.prometheus.generated.yml`, not in git). **Upgrading an
  existing production host**: run `gen-production-env.sh` again, or add
  the line by hand (`openssl rand -hex 32`), before starting. A
  Prometheus that is not started by `start.sh` needs
  `authorization: { credentials: <token> }` in each ACS scrape job. In
  the lab the token is optional. The CWMP listener is reachable from
  device networks and serves `/metrics` too, which is why this is
  required.
- **Breached passwords.** Set `ACS_PASSWORD_BREACH_CHECK_URL` on the API
  to refuse new operator passwords that appear in published breaches.
  It needs outbound HTTPS from the API to that address; only a
  five-character digest prefix is sent. If the lookup fails the API logs
  `breached-password lookup failed` and accepts the password on the
  other rules.
- **More than one replica.** Set `ACS_SHARED_RATE_LIMIT=true` on the API
  and the adapter, so a caller's request rate is counted across all of
  them (tables `rate_limit_windows`, which holds digests). Sign-in
  attempt limits are shared regardless.
- **Sign-in attempts** are counted in the database as well as in each
  process (table `auth_attempt_windows`, which holds digests, not names).
  If the database cannot be reached the per-process limit still applies.
- **Passwords** set from now on need 12 characters and cannot be the
  username, a run, or a common word with digits added. Existing passwords
  are not checked until they are changed.
- **Audit trail.** New actions: `BSSTokenIssued`, `BSSClientAuthFailed`,
  and `BSSReadsSummary` (one row per client, customer and route for each
  five minutes in which that client read that route).
- **Console image** listens on **8080** as an unprivileged user (it was
  80 as root). The Compose file maps it; a deployment with its own port
  mapping or proxy upstream for the console container must change 80 to
  8080.
- **Images** are pinned by digest: the base images of the five
  Dockerfiles and the six third-party images in the Compose file.
  Dependabot raises them; a build or pull that cannot find a digest
  fails instead of using different content.

## A resent order must be the same order

An integration that sends an `external_order_id` again gets the original
order back only if the request is the same (action, role, parameters).
If it changed anything, the answer is `409 ErrIdempotencyKeyReused` and
the device is sent nothing more. Before, the changed request was
answered `202` as if accepted, while the device had the original.

- A `WARN` line `order ID resent with a different request` in the
  adapter log names the order and account. It means the integration is
  amending orders in place: it has to send an amendment under a new ID.
- Orders placed before this version have no request on record to compare
  with, so a resend of one of those is still answered with the original.

## The adapter's calls name their customer

The BSS adapter reaches the operator API with one shared service token.
Each call now also says which customer it is for, and the API lets it
touch that customer's devices and their jobs only. The token by itself
no longer reaches every device.

- **Nothing to configure.** The adapter takes the customer from the
  integration that sent the request, or from the order when a worker
  retries it. In the production profile with `naas`, the API refuses a
  call that names none. The API log line `BSS adapter service calls
  must_name_customer=true` confirms it.
- **Upgrade order**: restart the adapter before the API (the order the
  rolling upgrade above already uses). A new adapter with an old API
  works; an old adapter with a new production API is refused.
- **If orders fail with `ErrACSUnreachable` (502) right after an
  upgrade** and the API log shows `403` for the adapter: an old adapter
  is still running, or the order belongs to an account no customer owns
  (created from the console or by a fleet-wide client before the ISP's
  client was bound). Assign the account to its customer
  (`PUT /api/v1/bss/accounts/{id}/customer`). As a temporary measure
  `ACS_SERVICE_CALLS_REQUIRE_CUSTOMER=false` on the API lets unnamed
  calls through again.
- **Fixed with this**: reading an account's reconciliation
  (`GET /bss/v1/devices/{id}/reconciliation`) and the Wi-Fi values of a
  TMF640 service returned 502 whenever operator authentication was on,
  because the API refused the adapter's read of the named parameters.

## The console session is a cookie

The console no longer keeps the operator's session token in browser
storage. A sign-in sets a cookie (`acs_session`) that page scripts cannot
read; the browser sends it with the console's API calls.

- **After upgrading**, every operator signs in once more: the token an
  older console stored is discarded.
- **The console and the API must be on the same site**: the same host, or
  hosts under one registered domain (`console.isp.example` and
  `api.isp.example`). Ports do not matter. `localhost` and `127.0.0.1`
  are different sites: use one name for both.
- **`ACS_API_CORS_ORIGIN`** (default: `ACS_FRONTEND_BASE_URL`) must be the
  console's exact origin. `*` is refused in production.
- **A TLS-terminating proxy** in front of the API needs nothing special:
  cookies pass through. In the production profile the cookie is always
  `Secure`; in the lab it is `Secure` when the proxy sends
  `X-Forwarded-Proto: https`.
- **If operators are asked to sign in on every reload**, the cookie is
  not reaching the API. The API log says so at start when it will not
  issue one (`the console session is not kept in a cookie`): the origin
  is `*`, or `ACS_WEBGUI_ALLOW_SAME_ORIGIN=true` is set. Otherwise the
  console and the API are on different sites, or the proxy strips
  `Set-Cookie`. The console still works in that state, holding the
  session in memory.
- **Scripts** that sign in and send `Authorization: Bearer <token>` are
  unchanged. A script that wants to use the cookie instead must send the
  `X-ACS-CSRF: 1` header on anything that is not a read.
- **Signing out** revokes every session of that operator, as before, and
  removes the cookie from that browser.

## Account IDs are per customer

An ISP's `account_id` and order IDs are its own: two customers can have
an account of the same ID (`docs/TENANT-SCOPED-IDS-DESIGN.md`).

- **In the console** the BSS / NaaS mapping list shows the customer next
  to each account ID, and the console passes it along when you act on a
  row. Nothing changes while IDs do not repeat.
- **In API calls and scripts** that address an account by ID
  (`/api/v1/accounts/{id}/profile`, `/api/v1/bss/mappings/{id}/...`,
  `/api/v1/bss/accounts/{id}/customer`): if the ID is used by more than
  one customer the call is refused with `409` and does nothing. Add
  `?customer_id=<customer>`, or `customer_id=none` for the account no
  customer owns.
- **Assigning an account to a customer** is refused (`409`) when that
  customer already has an account of the same ID. Decide which of the
  two is the real one; there is no merge.
- **An account from before an ISP's client was bound** (created from the
  console or by a global client, and it has mappings or orders) is not
  taken over by the ISP's first write: the ISP gets `404` on that ID
  until you assign the account to it. A `WARN` line "bound client refused
  an account with legacy data" in the adapter log names the account.
- **Upgrading**: migrations 0098 and 0099 are forward-only and rewrite
  the account columns of the event table once. Take a backup first
  (`scripts/backup.sh`) and run them in a quiet period. Lab data: 100
  events, under a second; a production-sized event table has not been
  timed.
- **Alert incidents** are labelled with the account ID and the device.
  Two customers' same-numbered accounts share the label; use the device
  to tell them apart.

## Separate database logins per service

`acs` owns the schema and, in the Compose Postgres, is a superuser: a
service that connects as it can read and change every table and run SQL as
superuser. `scripts/db-service-roles.sh` gives each service a login of its
own, without superuser, with only the table privileges its code uses:

| Role | Service | Cannot reach (examples) |
|---|---|---|
| `acs_gateway` | `cmd/acs` | operator accounts, two-step sign-in secrets, OAuth clients, webhook secrets |
| `acs_api` | `cmd/api` | (reads and writes almost every table: it is the operator console) |
| `acs_bss` | `cmd/bssadapter` | operator accounts, two-step sign-in secrets, password-reset tokens, device credentials, role permissions |
| `acs_usp` | `cmd/uspc` | operator accounts, OAuth clients, webhook secrets |

None of the four can create, alter or drop anything. `acs` remains the
owner and is used by `cmd/migrate`, `scripts/backup.sh` and
`scripts/restore.sh` only.

- **New installs: on by default.** `scripts/gen-env.sh` writes
  `ACS_DB_SERVICE_ROLES="1"` into a newly generated secrets file, and
  `scripts/start.sh` then runs `scripts/db-service-roles.sh` once, before
  `cmd/migrate`, when the four DSNs below are not set yet. Later starts
  see the DSNs and change nothing (passwords are not rotated). If `psql`
  is missing or the script fails, the services start with the shared
  login and a warning.
- **Existing installs (secrets file from before this, e.g. the lab):**
  nothing changes on its own, since `gen-env.sh` never rewrites an existing
  file; `scripts/start.sh` prints a `WARNING ... superuser` block on every
  start until you switch. Switch-over, once, in a quiet moment (no data is
  touched; only roles, grants and four lines in `~/.acs-secrets.env`):
  1. `scripts/backup.sh` (as always before a change).
  2. `command -v psql || sudo apt-get install -y postgresql-client`
  3. `scripts/db-service-roles.sh && scripts/stop.sh && scripts/start.sh`
  4. Check as below. To have `start.sh` recreate the logins itself after a
     database rebuild, also add `export ACS_DB_SERVICE_ROLES="1"` to
     `~/.acs-secrets.env` (optional).
- **Turn on (by hand)**: `scripts/db-service-roles.sh`, then `scripts/stop.sh &&
  scripts/start.sh`. It creates the roles, writes
  `ACS_CWMP_POSTGRES_DSN`, `ACS_API_POSTGRES_DSN`, `ACS_BSS_POSTGRES_DSN`
  and `ACS_USP_POSTGRES_DSN` to the secrets file, and runs `cmd/migrate`,
  which grants the privileges. Check: the `cmd/acs` log says
  `migrations verified, none applied`, and
  `grep -c "permission denied" ~/acs-logs/*.log` stays at 0.
- **Turn off**: `scripts/db-service-roles.sh --disable`, restart. Every
  service uses `ACS_POSTGRES_DSN` again and the four logins are closed.
  It also sets `ACS_DB_SERVICE_ROLES` to `"0"` when the secrets file has
  that line, so the next `start.sh` does not turn them back on.
- **Rotate the passwords**: run the script again, restart.
- **Upgrades**: nothing extra. The privileges are a table in the code
  (`backend/internal/store/dbroles/manifest.go`); each `cmd/migrate` run
  sets the roles to exactly that table, so a release that adds a table
  grants it and one that stops using a table takes it away.
- **After a restore**: `scripts/restore.sh` recreates the schema without
  privileges. Run `cmd/migrate` (or `scripts/start.sh`, which does) before
  the services start, or they are refused every table.
- **If a service logs `permission denied for table ...`**: that is a
  missing grant, which the build's tests are meant to catch. Restore
  service with `--disable` and a restart, then report the table and the
  service.
- `scripts/start.sh` starts each service without the owner's login in its
  environment. The secrets file itself is still readable by the account
  the services run as: the roles limit what a service can be made to do
  through its database connection, not what someone with a shell as that
  account can read. Separate OS accounts or a secrets manager close that.
- The Compose `containerized` profile has its own way in: set
  `ACS_GATEWAY_DB_PASSWORD`, `ACS_API_DB_PASSWORD`, `ACS_BSS_DB_PASSWORD`
  and `ACS_USP_DB_PASSWORD` (hex) in `infra/.env` or the shell. The
  `db-roles` step creates the logins, the `migrate` step grants their
  privileges, and each service then connects as its own login without the
  owner's password in its environment. To rotate, change the values and
  bring the profile up again. To go back, unset them: the services use
  the owner login again (the roles stay, unused).

## Secret rotation

- `ACS_JWT_SIGNING_SECRET`: rotating it invalidates every operator
  session, browser ticket, and transfer-URL token at once — rotate in a
  maintenance window; in-flight firmware downloads with old signed URLs
  will fail and be dead-lettered after the 24 h transfer deadline.
- Operator sessions: `POST /api/v1/auth/logout` (self) or a superadmin
  password reset both bump `token_version` and revoke outstanding JWTs.
- CPE credentials: rotate per device via
  `POST /devices/{id}/credentials/rotate` (`CWMP_DIGEST` self-activates
  on the device's next authenticated Inform; `CONNECTION_REQUEST` needs
  the explicit activate step). The shared `ACS_DIGEST_*` pair keeps
  working for un-rotated devices.
- `ACS_CWMP_BOOTSTRAP_PASSWORD` (the shared first-contact login,
  `acs-bootstrap`): rotate it when it may have been seen (a screenshot of a CPE
  settings page, a shared log). It is only used for a CPE's first contact; a
  device that has graduated uses its own credential. Never print the value.
  1. Check nothing still depends on it. Each device should have an `ACTIVE`
     `CWMP_DIGEST` credential of its own:
     `docker exec <postgres container> psql -U acs -d acs -c "select left(d.oui_serial,6) as device, d.cwmp_auth_mode, coalesce((select string_agg(c.status, ',') from device_credentials c where c.device_id=d.id and c.credential_type='CWMP_DIGEST'),'none') as own_logins from devices d"`.
     If one shows `none` or `PENDING`, stop and find out why before rotating: it
     would lose contact. (Graduation is enforced in the production profile only;
     in the lab profile a device may keep using the shared login.)
  2. Copy the secrets env file, mode 600, next to itself.
  3. Replace only that one line with a new random value (at least 16
     characters, e.g. `openssl rand -hex 24`), and confirm exactly one such line
     remains.
  4. Restart the stack with `./scripts/start.sh`, then confirm readiness and that
     the devices are online in Inventory.
  5. Clear the old password wherever it was typed (a CPE's TR-069 form), and
     shred the copy from step 2.
  Keep the legacy shared `ACS_DIGEST_*` pair separate: it is a different secret.
- `ACS_CREDENTIAL_ENCRYPTION_KEY`: set identically on cmd/api and
  cmd/acs. There is no re-encryption tool; rotating it orphans stored
  credential ciphertexts — rotate device credentials afterwards.

## Standalone or NaaS: the integration switch

`ACS_INTEGRATION_MODE` is `naas` (the default) or `standalone`. Set the same
value for `cmd/api` and `cmd/bssadapter` and restart both.
`gen-production-env.sh` asks for it as `ACS_PRODUCTION_INTEGRATION_MODE` and
has no default, so it is a decision each time.

- **Standalone** is for running the ACS on its own, for example while the
  NaaS platform is still being developed or during an incident on that
  side. The adapter stays up (so launchers and health checks are unchanged)
  but answers `503 ErrIntegrationDisabled` on every integration route and
  runs no webhook, reconciliation or order worker. The API stops accepting
  the adapter's service token. The console hides BSS / NaaS and shows
  "Standalone" in the sidebar.
- **Switching back** to `naas` needs the adapter's production settings
  (below). Nothing was deleted while it was off. Orders the platform tried
  to place while it was off were refused with a 503, not queued: the
  platform must resend them. Webhook deliveries that were pending resume.
- **To check which mode is live:** the sidebar footer in the console, or
  `curl http://127.0.0.1:8090/readyz` on the host (standalone says so), or
  the `integration mode` line in the API log at start-up.

Testing the NaaS platform against a live ACS: do it against a separate
lab-profile ACS, not the production one. If it must be the production ACS,
it has to be `naas` mode with the full production settings; there is no
relaxed in-between, on purpose.

## Strict device ownership (before a second ISP)

By default an unassigned device joins the first ISP whose integration names
its serial. `ACS_BSS_REQUIRE_ALLOCATED_DEVICES=true` on the adapter changes
that: an ISP can map or pre-provision only a serial already allocated to
it. Allocate serials with the device import (Administration → Tenancy →
Bulk device import, with `customer_id`) or by setting the customer on a
device. With it on:

- a serial that is unknown, unallocated or another ISP's gets the same
  refusal, so it cannot be used to probe other ISPs' stock;
- a device whose sale has ended returns to the unassigned pool and must be
  allocated again before it can be sold by an integration;
- operators are not affected: sales and mappings made from the console work
  as before.

## Production profile: operator and integration plane

Under `ACS_DEPLOYMENT_PROFILE=production`, `cmd/api` and `cmd/bssadapter`
refuse to start unless the strict settings are in place, and say which are
missing. The four `ACS_BSS_*` rows and `ACS_TRUSTED_PROXY_CIDRS` apply only in
`naas` mode; in `standalone` the adapter asks for nothing. `scripts/gen-production-env.sh` writes them;
`scripts/security-preflight.sh` checks them before anything starts.

| Setting | Required value | If it is wrong |
|---|---|---|
| `ACS_BSS_REQUIRE_CUSTOMER_BOUND_CLIENTS` | `true` | Adapter does not start. Fleet-wide and account-listed OAuth clients stop working: re-issue each integration a client bound to its customer (BSS / NaaS → OAuth2 clients). |
| `ACS_BSS_API_TOKEN` | unset | Adapter does not start. Anything still using the shared token must move to an OAuth client first. |
| `ACS_BSS_ALLOWED_CIDRS` | the platform's source networks, no `/0` | Adapter does not start. A caller outside the list gets `403 ErrSourceNotAllowed` and a `source is outside ACS_BSS_ALLOWED_CIDRS` warning is logged with its address. |
| `ACS_TRUSTED_PROXY_CIDRS` | the ingress proxy | Adapter does not start (when on loopback without its own TLS). If set wrongly, every caller looks like the proxy and is refused. |
| `ACS_MFA_REQUIRED_ROLES` | `superadmin,manager,noc` or `all` | API does not start. Operators in those roles set up two-step sign-in at their next sign-in. |
| `ACS_WEBGUI_ALLOW_SAME_ORIGIN` | not `true` | API does not start. |
| `ACS_DEVICE_NET_ALLOWED_CIDRS` | the CPE management networks (and VPN overlay), no `/0` | API does not start. A device whose `ConnectionRequestURL` or `UDPConnectionRequestAddress` is outside the list gets `BLOCKED_BY_POLICY` and is reached at its next periodic Inform instead; the web-GUI proxy and console bridge refuse it too. |
| `ACS_CONNECTION_REQUEST_ALLOW_BASIC` | unset or `false` (default) | Not a start check. Leave it off: a CPE that offers only `Basic` is not woken (`HTTP_401`) and is reached at its next periodic Inform. Setting `true` sends the Connection Request password in clear to such devices. |
| `ACS_INSECURE_DEV_MODE` | not `true` | Neither starts. |

**Moving an existing production host onto this:** before restarting, (1) make
sure every BSS integration uses a customer-bound OAuth client, (2) find the
platform's source addresses (the adapter's access log, or ask the platform
team) and export `ACS_PRODUCTION_BSS_ALLOWED_CIDRS`, (3) tell operators they
will be asked to set up an authenticator app at next sign-in, then re-run
`gen-production-env.sh` and `start-production.sh`. The NaaS platform changing
its egress addresses is now an outage for the integration until the list is
updated: agree a notice period with them.

## Operator two-step sign-in (MFA)

Operators can add a code from an authenticator app as a second sign-in
step (their name in the sidebar → Account). `ACS_MFA_REQUIRED_ROLES`
on cmd/api makes it mandatory for the roles it lists (`superadmin,manager`,
or `all`): such an operator sets it up at their next sign-in and cannot
turn it off. cmd/api refuses to start with that variable set and no
`ACS_CREDENTIAL_ENCRYPTION_KEY`, since the secrets are sealed with it.

- **Lost phone, another admin available:** Administration → Operators →
  *Reset two-step* on their row. They are signed out; the reset is audited
  as `OperatorMFAReset`.
- **Lost phone, no other admin:** `scripts/reset-admin-password.sh` clears
  the bootstrap admin's two-step sign-in as well as resetting the password.
- **Recovery codes:** ten are shown once at set-up; each signs in once.
  Only hashes are stored, so they cannot be read back, only replaced
  (Account → New recovery codes).
- **Rotating `ACS_CREDENTIAL_ENCRYPTION_KEY`** makes stored two-step
  secrets unreadable: affected operators cannot pass the second step.
  Reset them as above (or run the break-glass script) after the rotation.
- **Clock:** codes depend on time. Keep the API host on NTP; one 30-second
  step of drift either way is tolerated.
- Audit actions: `OperatorMFAEnabled`, `OperatorMFADisabled`,
  `OperatorMFAReset`, `OperatorMFAFailed`, `OperatorMFARecoveryCodeUsed`,
  `OperatorMFARecoveryCodesRegenerated`.

Devices and BSS/NaaS OAuth clients are not affected: this is the operator
console's sign-in only.

## Alert responses

| Alert | First moves |
|---|---|
| `ServiceDown` | `scripts/healthcheck.sh`, then service logs; a fail-closed config error prints exactly which variable is missing or placeholder. Include `uspc` rather than checking only ACS/API/BSS. |
| `StaleJobLeases` / `JobsDeadLettered` | Is cmd/acs running and reaching Postgres? Inspect `SELECT * FROM jobs WHERE fault_code='LEASE_EXPIRED' ORDER BY updated_at DESC LIMIT 20;` — the fault_string names the last holder. Requeue by re-creating the job via the API. |
| `FirmwareTransfersTimingOut` | Can the CPE reach `ACS_FIRMWARE_BASE_URL`? Signed URLs expire after 24 h — a rollout paused longer than that needs re-queuing. |
| `DatabasePoolSaturated` | Raise `ACS_DB_MAX_OPEN_CONNS` within Postgres `max_connections` headroom, or find the slow query (`pg_stat_activity`). |
| `CWMPAuthFailures` | Start a remote-IP capture before changing auth. Check for a fleet-wide credential mismatch/recent `ACS_DIGEST_PASSWORD` change or a scanner; for Huawei inspect the Digest retry/challenge behavior first. |
| `NoDevicesOnline` | The CWMP listener or its TLS cert: check `:7547` reachability from outside and certificate expiry. |

## SSH host-key change on a device

A legitimate key change (firmware reset) makes console sessions fail
with "host key does not match the key pinned". After verifying the
change out of band:
`DELETE FROM device_ssh_host_keys WHERE device_id = '<id>';` — the next
session re-pins (trust-on-first-use).

## Tenancy note (audit P2.2)

Row-level security was evaluated and deliberately not adopted: every
read/mutation path already goes through the central scope guard
(`getScopedDevice` / SQL scope predicates, negative-tested per route in
CI), and Postgres RLS would require per-request transaction-local
principal context on every one of ~25 repositories for a second copy of
the same predicate. Revisit if repositories ever get written against by
code that bypasses the handler layer.
## Production device-plane profile

The ordinary `scripts/gen-env.sh` and `scripts/quickstart.sh` flows are for
controlled lab and field qualification. Convert a host before admitting
production CPE traffic:

```bash
export ACS_PRODUCTION_BIND_ADDRESS=10.20.0.10
export ACS_PRODUCTION_ALLOWED_CIDRS=10.30.0.0/16
export ACS_PRODUCTION_TLS_CERT=/etc/acs/tls/fullchain.pem
export ACS_PRODUCTION_TLS_KEY=/etc/acs/tls/privkey.pem
export ACS_PRODUCTION_USP_CLIENT_CA_CERT=/etc/acs/tls/usp-client-ca.pem
source scripts/gen-production-env.sh
```

The generated profile applies the management CIDRs to both CWMP and USP,
requires a non-wildcard device-plane bind, and configures the USP client CA
used by the durable certificate-principal authentication layer.

Restart the host services after generating the profile and run
`scripts/field-preflight.sh`. Do not set
`ACS_CWMP_ALLOW_SHARED_ESTABLISHED=true` in production. The fleet-wide
CWMP credential is limited to the first Inform for a new inventory identity;
provision a per-device `CWMP_DIGEST` credential or mTLS identity before that
device's next session. This prevents one compromised fleet credential from
claiming an established device and receiving its queued work.
