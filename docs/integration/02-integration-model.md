# The integration model

Read this before writing production code. Almost every integration defect
we see comes from one of five assumptions in this document being wrong.

## 1. Nothing is synchronous

The ACS cannot reach a device on demand. Customer premises equipment sits
behind carrier NAT, sleeps, loses power, and opens a session to the ACS on
its own schedule. The ACS queues work and waits.

So every write returns `202 Accepted` with a `command_key`, and completion
arrives seconds to hours later.

```
BSS                    ACS                      Device
 │  POST /orders        │                          │
 ├─────────────────────▶│  queue job               │
 │◀── 202 + command_key │                          │
 │                      │                          │
 │                      │◀──── Inform (check-in) ──┤
 │                      ├──── SetParameterValues ─▶│
 │                      │◀──────── response ───────┤
 │                      ├──── read back to verify ▶│
 │                      │◀──────── values ─────────┤
 │◀── webhook: SUCCESS ─┤                          │
```

**Consequences for your design:**

- Never block a user-facing request on order completion.
- Never treat `202` as "done". It means "accepted and durably recorded".
- Model the order as pending in your own system until you observe a
  terminal status.
- Set no timeout shorter than your slowest realistic device check-in
  interval. If you must time out, mark the order *unknown*, not *failed* —
  and then poll, because it may still complete.

**`SUCCESS` is stronger than it looks.** The ACS reads the parameters back
from the device and confirms them before reporting success. It is not
merely the device's acknowledgement of the request.

## 2. Idempotency: `external_order_id` is the contract

`external_order_id` is yours to choose, must be unique per logical order,
and is the idempotency key. It is unique **among your own orders**: another
ISP on the same ACS can use the same value and neither of you will notice.

Resubmitting an identical order returns the **original** job with its
**current** status. Not a duplicate, not a conflict, not an error.
"Identical" means it asks for the same thing: the same action, role and
parameters. Field order and spacing do not matter.

| Situation | Do this |
|---|---|
| Request timed out, outcome unknown | **Resend the identical order.** |
| Connection dropped mid-request | **Resend the identical order.** |
| `5xx` from the ACS | Back off, then resend the identical order. |
| Genuinely a new change | New `external_order_id`. |
| Your key, already used by another ISP | Nothing: order IDs are per ISP. You get your own order, and no answer ever tells you another ISP used the value. |
| Your key, reused for a different one of your accounts | `409 ErrIdempotencyKeyReused`. One ID is one order. |
| Your key, same account, but a changed request (another action, role or parameter) | `409 ErrIdempotencyKeyReused`. The original order stands and the change is **not** applied. An amendment is a new order: new `external_order_id`. The same holds for a TMF640 `PATCH` repeated under one `X-Idempotency-Key`. |
| Retrying a *failed* order after fixing the cause | New `external_order_id` — the original is terminal. |

**The anti-pattern that causes real incidents:** appending a suffix or a
timestamp to retry (`ORD-123-retry-2`). That is a *new* order, and it will
dispatch a *second* change to the device. Retry means byte-identical
resubmission.

**The other writes have keys too:**

| Write | Idempotency key | Same key, different request |
|---|---|---|
| TMF641 service order | `externalId` | `409 ErrIdempotencyKeyReused` |
| TMF640 `PATCH /service/{id}` | `X-Idempotency-Key` header (required) | `409 ErrIdempotencyKeyReused` |
| `POST /bss/v1/mappings` (incl. `pre_provision`) | `Idempotency-Key` header (optional; per account; kept 24 h) | `409 ErrIdempotencyKeyReused` |

A replay answers with the first response and `Idempotent-Replayed: true`
(TMF641 answers `200` with the order as it is now). With `Idempotency-Key`,
a retry that arrives while the first request still runs gets
`409 ErrIdempotencyKeyInFlight` with `Retry-After`; a `5xx` is not kept, so
its retry runs again. Without the key a repeated mapping gets
`409 ErrRoleAlreadyAssigned`, so send one.

Order intent is recorded durably **before** dispatch is attempted, and a
background reconciler retries failed dispatches with exponential backoff,
dead-lettering after repeated failure. Your retry and ours cooperate
rather than compounding.

## 3. Error classes — what to retry and what not to

| Status | Code | Class | Your action |
|---|---|---|---|
| `400` | `ErrInvalidRequest` | Permanent | Fix the request. Never retry unchanged. |
| `401` | `ErrUnauthorized` or `invalid_token` | Permanent | Refresh the token once; if it recurs, stop and alert. Which code depends on where the token is checked (a missing or malformed header, a revoked client: `ErrUnauthorized`; a token checked by `/bss/v1` or TMF: `invalid_token`): switch on the status. |
| `404` | `ErrDeviceNotMapped` | Permanent | The device is unknown or the account has no active mapping. |
| `404` | `ErrJobNotFound` | Permanent | Wrong `command_key`. |
| `409` | `ErrRoleAlreadyAssigned` | Needs a decision | The role is occupied. Unassign or swap — do not retry. |
| `409` | `ErrIdempotencyKeyReused` | Permanent | A key reused for a different request. A bug on the caller's side. |
| `409` | `ErrAccountAmbiguous` | Permanent | Only a fleet-wide (global) client can get this: the `account_id` (or order ID) is used by more than one customer. Name the customer with the `customer_id` query parameter. A customer-bound client never sees it. |
| `409` | `ErrIdempotencyKeyInFlight` | **Retryable** | The first request with the key still runs; retry after `Retry-After`. |
| `409` | `ErrSaleWrongState` | Permanent | The sale's state does not allow the retry or cancel. Read the sale. |
| `400` | `ErrSecretHandleInvalid` | Permanent | The `wifi_password_handle` is unknown, expired, already used or another customer's. Store the secret again (§8.2). |
| `403` | `ErrTLSRequired` | Permanent | `POST /bss/v1/secrets` over plain HTTP. Use the TLS endpoint. |
| `503` | `ErrSecretStoreDisabled` | Permanent until the operator acts | The ACS has no secret store key; send the passphrase as `wifi_password` or ask the operator. |
| `429` | — | **Retryable** | Back off and retry. **Not** an auth problem. |
| `502` | `ErrACSUnreachable` | **Retryable** | Internal ACS engine unavailable. Back off and retry. |
| `500` | `ErrInternal` | **Retryable**, and report it | Back off, retry, and tell us. |

Every error is an RFC 9457 problem that keeps the older keys:

```json
{ "type": "urn:acs:problem:v1:ErrInvalidRequest", "title": "Invalid request", "status": 400,
  "detail": "human-readable detail", "code": "ErrInvalidRequest",
  "error": "ErrInvalidRequest", "message": "human-readable detail" }
```

Send `Accept: application/problem+json` to get that media type; otherwise
it is `application/json`. Switch on `code` (= `error`), not on `detail` —
details are for humans and may be reworded. The codes are a closed list
(`ProblemCode` in `openapi-bssadapter.yaml`). A request that worked under an
earlier contract version never gets a new code; a new endpoint or a new
parameter may bring new codes, added to the list with a minor version
(1.1.0 added the three secret-handle codes). A changed meaning comes only
with a new problem version (`v1` in `type`).

**Blanket retry-everything is wrong here.** Retrying a `400` hides a real
defect behind noise; retrying a `409` will never succeed. Classify first.

## 4. Rate limiting

A token-bucket limiter, per credential: **5 requests/second, burst 10** by
default. Exceeding it returns `429`.

- Back off exponentially with jitter. Do not retry tightly.
- Cache your OAuth2 token for its full hour. Fetching a token per request
  is the most common way integrations exhaust their own budget.
- Prefer webhooks to polling. One webhook beats a thousand polls.
- If you must poll, no more than every 30 seconds per job.
- Bulk operations should be paced deliberately, not fired in parallel.

Request bodies are capped at 1 MiB.

## 5. Webhooks versus polling

Use **webhooks** as the primary mechanism and **polling** as reconciliation.

Webhook delivery is at-least-once with retry, so:

- **Verify the HMAC signature on every delivery** before acting. An
  unverified webhook endpoint is a way for anyone to tell your BSS that an
  order succeeded.
- **Be idempotent on receipt.** The same event may arrive twice.
- **Return 2xx quickly.** Enqueue and process asynchronously; a slow
  endpoint causes retries.
- **Do not assume ordering.**

Because delivery is at-least-once and not guaranteed-once, run a periodic
sweep that polls any order still non-terminal after a threshold. Webhooks
make that sweep cheap rather than unnecessary.

## 6. Addressing the right device

An account can hold several devices, one per role: `gateway`, `ont`,
`extender`, `stb`, `ata`, `other`. At most one **active** device per role,
enforced in the database.

- Omitting `role` targets `gateway` — safe for single-device accounts and
  the reason older integrations still work.
- **Send `role` explicitly on every order** once any account can hold more
  than one device. It is the difference between changing the customer's
  gateway and changing their extender.
- Assignment is temporal: releasing a device records when and why, and the
  same device can later be reassigned. A device is bound to at most one
  account at a time.
- **Why** is one of `rma`, `upgrade`, `return`, `moved`, `corrected`
  (TMF641 `unassignReason`). Another value is refused with 400 before
  anything runs. Without one, a swap (delete then add, same role) records
  `upgrade` and a delete records `return`.
- **A TMF641 delete** names the role, and may name the device
  (`ouiSerial`, either id form). With `ouiSerial`, the item **fails and
  ends nothing** when another device holds the role: send it, so a stale
  view cannot end the wrong CPE. A role with no device is already deleted:
  the item completes. A delete also cancels the account's open sale in the
  role (a pre-provisioned CPE not yet in service; only the one for
  `ouiSerial` when given), with an `OnboardingStateChangeEvent`.

### 6.1 Device identity (`oui_serial`)

The canonical device id on every request and response is the ACS natural
key, built from the TR-069 `DeviceIdStruct` the CPE sends (USP agents use
the same rule):

- `OUI+ProductClass+SerialNumber`, joined by `+`, when the CPE reports a
  ProductClass; `OUI+SerialNumber` when it reports none. The middle segment
  is the TR-069 **ProductClass**, exactly as the CPE reports it.
- The OUI is upper-case hex with `:`, `-` and spaces removed.
- Any field may contain any character the CPE sends. A literal `+` or `\`
  inside a field is escaped as `\+` or `\\`, so ids never collide (a serial
  `SN+2` appears as `SN\+2`). Send ids exactly as the ACS returns them or as
  you computed them with this rule.
- For pre-provisioning, `OUI-ProductClass-Serial` and `OUI-Serial` (TR-069
  Annex style, unescaped) are also accepted; the ACS matches the sale on OUI
  and serial when the CPE first connects. Prefer the canonical form.

## 7. What the ACS does not know

It holds `account_id` as an opaque string and the device identity. It has
no tariff, billing state or contract.

Two exceptions exist so that NOC staff can find a caller's CPE:

- **Subscriber name and VIP flag (contract 1.2, optional).** Send
  `subscriber_name` and/or `vip` on `POST /bss/v1/mappings`, or on their own
  with `PUT /bss/v1/accounts/{account_id}/subscriber` (`tmf:write`). The
  ACS uses them only to build readable device names (for example
  "Jane Smith · ACC-1001 · Sandton · FastMile …A1B2") and for operator
  lookup. A name you send replaces any name an operator typed. Operators
  cannot change a name you sent. An empty `subscriber_name` clears it.
- **Site address**, from `place` on a pre-provisioned sale.

Both are personal information. Operators see them only for their own
customers, and every lookup by name or address is written to the audit
log. Send the minimum: a display name, not ID numbers or contact details.

**Your BSS remains the system of record.** Do not expect the ACS to answer
questions about customers. Do not store any other BSS-authoritative data
here: it will drift. When a subscriber's name changes, send the new name.

The `service_plan` field on a mapping is a label the ACS stores and hands
back. It does not interpret it or change device behaviour based on it.

## 8. Security expectations

- **Credentials:** OAuth2 client-credentials, per integration. The secret
  is shown once. Store it in a secret manager, not in configuration files
  or source control.
- **Revocation** takes effect within about 15 seconds, for both new token
  requests and already-issued tokens. If you suspect a leak, ask the
  operator to revoke immediately; there is no rotate-in-place, a
  compromised client is revoked and replaced.
- **Wi-Fi passwords are write-only.** You can set one; no API returns one.
  This is deliberate and will not change. Send them as sealed handles
  (§8.2) so they are not stored in the order or the job either.
- **mTLS** is available as additional transport hardening. It supplements
  the bearer token rather than replacing it.
- **Log hygiene:** `wifi_password` (and the `value` of `POST
  /bss/v1/secrets`) appears in request bodies you send. Redact it in your
  own logs. A handle is not secret.

### 8.1 Customer-bound clients (one ISP, one customer)

An OAuth client can be **bound to one ACS customer** (an ISP). This is the
recommended model for an ISP or NaaS platform, and the only one accepted
when the ACS runs with `ACS_BSS_REQUIRE_CUSTOMER_BOUND_CLIENTS=true`.

- **Your IDs are your own.** `account_id`, `external_order_id` and the
  TMF641 `externalId` are unique per customer, not across the ACS. Use
  whatever numbering your BSS has; no prefix is needed. Another ISP using
  the same value has its own account or order, and nothing you send or
  receive is affected by it or reveals it. The same holds for the
  `sourceKey` of events and alarms you report.
- **Accounts belong to customers.** The first *write* a bound client makes
  for a new `account_id` (a mapping, an order, a TMF641 order, a webhook)
  registers that account for its customer. A bound client only ever sees
  its own customer's accounts: an ID it has not written to reads as
  **404**, whether or not another ISP uses that ID.
- **Rows have owners too.** A service, order, Monitor, sale or webhook
  subscription addressed by its own ID is found only if it is your
  customer's; anyone else's is **404**.
- **Devices follow the account.** Mapping a device with no customer to a
  bound account gives the device that customer. A device of another
  customer is not found (404 `ErrDeviceNotMapped`). The device only
  changes customer when the mapping is actually written.
- **Pre-provisioned sales** (`pre_provision`, TMF641 `add` for an unseen
  CPE) belong to the account's customer. Plan codes resolve only to that
  customer's plans or shared ones. An explicit `customer_id` (mapping) or
  `customerId` (TMF641 order) must be the account's customer, else the
  request is refused (409 on mappings, a FAILED item on TMF641).
- **Accounts from before binding.** An account that nobody owns and that
  already has mappings, orders, service orders or webhooks (written from
  the console or by a global client) is very likely yours from before
  your client was bound. A bound client's write to that ID is refused
  with 404 rather than starting a second, empty account beside it, until
  an operator assigns the existing one
  (`PUT /api/v1/bss/accounts/{account_id}/customer`, superadmin). Only an
  operator can move an account between customers, and not onto an ID the
  customer already uses.
- **Fleet-wide (global) clients name the customer.** A client that is not
  bound has no customer of its own. While an ID is used by one customer
  only, it resolves as before. Once two customers use it, the call is
  refused with `409 ErrAccountAmbiguous` until it says which:
  `?customer_id=<customer>` (`customerId` also accepted; `none` means the
  account no customer owns). A client limited to a list of account IDs
  cannot name a customer, and a bound client's parameter is ignored.
- **Scopes apply to `/bss/v1` too.** A bound client needs the same scope
  as the TMF counterpart of each call: `tmf:read` for reads, job status,
  reconciliation and preflight; `tmf:write` for mappings and webhooks;
  `tmf:execute` for orders. A missing scope is 403 `insufficient_scope`,
  checked before an account is claimed. Grant an integration only what
  it uses. (Clients that predate binding keep the older rule, where scopes
  govern only the TMF APIs.)
- **Asserting your binding.** The token response carries `customer_id`,
  and the JWT carries it as `cust`. A client cannot be both bound and
  fleet-wide; `account_ids` on a bound client narrows it further.
- **Fleet-wide operations** (a webhook with no `account_id`, TMF lists
  without `accountId`) need a global client, which
  `ACS_BSS_REQUIRE_CUSTOMER_BOUND_CLIENTS=true` disables together with the
  shared `ACS_BSS_API_TOKEN` and the unauthenticated lab mode.

### 8.2 Sealed secret handles (Wi-Fi passphrases)

A passphrase sent as `wifi_password` is stored in the clear: in the BSS
order until the order is dispatched to the ACS (or dead-lettered; an order
waiting to be retried keeps it, since the retry sends it), and in the job
until the job finishes. Send a handle instead and the ACS keeps the value
only sealed, briefly, and only until it writes it to the CPE:

1. `POST /bss/v1/secrets` `{"value": "<passphrase>"}` (scope `tmf:write`,
   TLS only) returns `201 {"handle": "sh_…", "expires_at": "…"}`. Optional
   `ttl_seconds`: 60 up to the ACS's `ACS_BSS_SECRET_TTL` (15 minutes
   unless the operator changed it), which is also the default.
2. Name the handle where the passphrase would go: `wifi_password_handle`
   in `POST /bss/v1/orders` (and preflight) or a TMF641 `modify` item, or a
   `WiFiPasswordHandle` characteristic in a TMF640 PATCH. The order
   **claims** the handle for its device; a second order naming it is `400
   ErrSecretHandleInvalid` (a TMF641 item FAILS with that note). Preflight
   checks the handle without claiming it.
3. When the ACS sends the write to the CPE it opens the handle, which
   **deletes** it. The job keeps the handle, never the value.

What you can rely on:

- **Sealed at rest** with AES-256-GCM under `ACS_BSS_SECRET_KEY`, a key
  separate from the database credentials; the handle and owner are bound
  into the ciphertext.
- **Never** in an order, a job, the parameter cache, an audit record, an
  event, a webhook or a log line. Our canary test pushes a marker value
  through an order and scans every table, the logs and the internal calls
  for it.
- **Per customer.** A handle belongs to your client's customer (a global
  client's handles belong to global clients). Another customer's handle is
  `400 ErrSecretHandleInvalid` in an order and `404` on delete, exactly
  like an unknown one. Account-listed clients cannot use handles (`403`).
- **Single use, short life.** Deleted when used and when it expires;
  `DELETE /bss/v1/secrets/{handle}` discards one you will not use.

The retry story: a handle opens once. If the job fails after the write was
sent (the CPE refused it, the session dropped and the job was dispatched
again), or waited past `expires_at` for its device, it FAILS with
`SECRET_HANDLE_UNAVAILABLE` or the CPE's fault. Store the secret again and
send a **new** order (new `external_order_id`). A retry of the *same*
order id answers with the existing order and claims nothing, so it does not
need a new handle. Order soon after storing: an offline device may not
connect before the handle expires.

`POST /bss/v1/secrets` is not idempotent; a retried POST makes a second
handle and the unused one expires. With `ACS_BSS_REQUIRE_SECRET_HANDLES=true`
the ACS refuses a plain `wifi_password` (`400 ErrInvalidRequest`).

## 9. Known limits to design around

- **One action per order.** `MODIFY_WIFI` only, today. An order carries one
  action against one device.
- **`SUSPEND` / `ACTIVATE` return `400`** until the operator configures a
  walled-garden mechanism. This is deliberate: disabling a router's WAN
  interface would sever the very path the ACS needs to reactivate it. If
  your rollout needs suspend, raise it early — it needs a per-vendor
  decision before it can be built safely.
- **No scheduled activation.** Orders execute as soon as the device
  permits. Schedule on your side.
- **Dead-lettered orders are not automatically requeued.** After repeated
  dispatch failure an order is parked for operator attention. Surface such
  orders rather than retrying indefinitely.
- **Exactly-once has one narrow residual gap.** Concurrent submissions and
  multiple ACS instances are handled safely and cannot double-dispatch. A
  process crash in the precise window between a dispatch succeeding and
  that success being recorded could, in principle, allow the reconciler to
  dispatch a second time. Closing it fully requires idempotency support on
  an internal interface that does not yet have it. For a Wi-Fi change the
  practical effect is the same value written twice; we disclose it so you
  can judge it for your own use cases.

## 10. A correct integration, in short

1. Cache the OAuth2 token for its hour.
2. Register one webhook; verify its signature; be idempotent on receipt.
3. Send `role` explicitly on every mapping and order.
4. Generate a stable `external_order_id` per logical order and **persist it
   before calling**, so a retry after a crash reuses it.
5. Treat `202` as accepted, never as done.
6. Classify errors — retry only `429`, `502`, `5xx`.
7. Back off with jitter.
8. Sweep periodically for non-terminal orders.
9. Never log a Wi-Fi password.
10. Keep the BSS authoritative for customer data.
