# 03. Key management

Epic label: `epic:key-management`. Estimate: 36 h, of which 16 h shipped in
v1.1 and 20 h are not scheduled.

## Goal

Give API keys the controls an operator needs once more than one app shares
a server. v1.1 has limited permissions and a way to replace a leaked secret
without changing the public key id. Rate budgets of their own, an expiry
date, live visibility and a way to drop abusive connections without
revoking the key are not scheduled.

## Current state

* **Key record.** `internal/store/store.go: Key`:

  ```go
  type Key struct {
      ID             string
      Name           string
      SecretHash     string
      PrevSecretHash string
      PrevExpiresAt  *time.Time
      Scopes         *auth.Scopes
      CreatedAt      time.Time
      RevokedAt      *time.Time
  }
  ```

  The `Store` interface can create, look up, list and revoke a key and
  replace its secret (`RotateSecret`). Nothing else about a key can be
  changed.
* **Schema.** `internal/store/migrate.go` keeps an ordered, append-only
  `migrations` slice using `PRAGMA user_version`. It holds the version-1
  baseline and one step for each of the two features in v1.1.
  `validateMigrations` requires contiguous versions, each step runs in a
  `BEGIN IMMEDIATE` transaction, and `preflight` refuses a database newer
  than the binary.
* **Rate.** One `ratelimit.Limiter` in `cmd/wirefan/main.go: run` serves
  every key. Each key has a bucket of its own in it, all with the rate and
  burst of `--key-rate` and `--key-burst`.
* **Permissions.** `internal/conn/handler.go` and `internal/server/rest.go`
  check the scopes of a key that has some. A key without scopes has full
  access.
* **Expiry.** `internal/server/upgrade.go: ServeHTTP` and
  `internal/server/rest.go: checkSecret` gate only on `RevokedAt`.
* **Admin API.** `internal/server/rest.go: RegisterAdmin`: create, list,
  revoke and rotate. `create` decodes with `DisallowUnknownFields`.
* **Closing conns.** `internal/hub/hub.go: CloseKey` closes every conn on a
  key and records the key in `closedKeys`, which `Add` consults forever
  after; it is an admission barrier for revocation, so it cannot be used to
  kick connections from a key that stays valid.

## Schema

Each feature appends its own migration step. Version numbers are assigned
in merge order because `validateMigrations` requires a contiguous list, so
the next one is 4, whichever feature it is for. All new columns are
nullable, and `NULL` means "behaves as in 1.0", so every migrated key keeps
its behavior. A step is one-way: an older binary refuses the migrated
database.

| Feature | Columns | Version |
| ------- | ------- | ------- |
| Scopes | `scopes TEXT NULL` (JSON) | 2, in v1.1 |
| Rotation | `secret_hash_prev TEXT NULL`, `prev_expires_at INTEGER NULL` | 3, in v1.1 |
| Rate overrides | `rate_rps REAL NULL`, `rate_burst INTEGER NULL` | not scheduled |
| Expiry | `expires_at INTEGER NULL` (Unix ms, like the existing timestamps) | not scheduled |

`store.Key` gains matching fields, and both the memory and SQLite stores
implement them.

## Shipped in v1.1

### Scopes and channel-prefix allowlists

[#61](https://github.com/EthanY33/wirefan/issues/61). `POST /v1/keys` takes
`scopes` with `publish: false`, for a key that may only listen, and
`channel_prefixes`, for one that may use only some channels. What a key may
not do gets `FORBIDDEN_SCOPE` on a WebSocket and `403` from
`/v1/auth/sign` and `/v1/publish`. `docs/PROTOCOL.md` 13.2 has the rules,
`docs/DEPLOY.md` ("A key that can only listen") has the setup for a web
page, and `docs/DESIGN.md` 5.1 has the reasons.

Built differently from the plan, or settled while building:

* There is no `subscribe` field. A publish on a WebSocket needs a
  subscription first, so a key that may not subscribe could do nothing
  there. The field is refused, so it can still be added later.
* An empty `channel_prefixes` list is refused instead of meaning any
  channel, and so is a `null` or a scope that limits nothing. Each of them
  could be a slip that hands out full access.
* Every key can read `_wirefan-stats`, which holds only totals.
* Scopes are fixed when the key is made. To change them, make another key.
* The id of a key that may publish is worth hiding now, so new key ids come
  from `crypto/rand` and cannot be worked out from other ids.

### Secret rotation

[#64](https://github.com/EthanY33/wirefan/issues/64).
`POST /v1/keys/{id}/rotate` gives a key a new secret and keeps its id, its
connections and the tokens already signed. The old secret works for another
24 hours, or for as long as `?grace=` says. `docs/PROTOCOL.md` 13.3 has the
rules, and `docs/DEPLOY.md` ("Replace the secret of a key") has the steps
for a planned change and for a leak.

What the plan left open:

* A key has at most two secrets that work. A second rotate stops the oldest
  at once.
* A revoked key gets `409`. The longest grace is `720h`, `grace=0` stops the
  old secret at once, and anything wrong in the query gets `400` instead of
  the default, so that a typo after a leak cannot leave the old secret
  valid for a day.
* Revoking does not clear the hashes. They stay in the row, because a
  revoked key is refused before any hash is looked at.
* A rotate closes no connection, and a token does not say whose secret
  signed it. After a leak the runbook therefore ends with a restart.

## Not scheduled

The issues of these three items are closed. Their design is kept here in
full, together with what turned up after it was written.

### Per-key rate overrides

Not scheduled ([#60](https://github.com/EthanY33/wirefan/issues/60), 8 h).
Keys already have separate buckets, so one app cannot use up another app's
rate, and `--key-rate` and `--key-burst` change the budget for all of them.
What is left is giving keys different numbers. Nothing needs that yet, and
it takes a one-way change to the key database. Until then an operator
cannot give one key a lower limit than the others.

`POST /v1/keys` accepts optional `rate_rps` and `rate_burst`; `GET /v1/keys`
returns them when set. `Limiter.Allow` takes the effective limits
(`Allow(key string, rps float64, burst int)`, or a resolver function set at
construction), and the conn resolves its key's limits once at upgrade from
the `Key` that `UpgradeHandler` already loads. Keys without overrides use
the server default (`--key-rate` and `--key-burst`). This makes a starved
key visible through `wirefan_rate_limited_total{scope="key"}`. It does not
stop one visitor starving a shared key on its own; that is the per-IP
sub-limit in [01-abuse-resistance.md](01-abuse-resistance.md).

What to know before building it:

* `rate_burst` must not go above `--key-burst`. The send queue of every
  connection is sized from that flag (`Limits.sendQueueSlots` in
  `internal/conn/conn.go`), and a burst that does not fit into the queue
  disconnects subscribers that are reading. Refuse a higher value in
  `POST /v1/keys`, and decide what happens to a stored one when the
  operator lowers the flag.
* `POST /v1/publish` draws on the same bucket and has to use the same
  limits. `authKey` in `internal/server/rest.go` returns the `Key` it needs.
* `docs/PROTOCOL.md` sections 9 and 13 and `docs/DEPLOY.md` ("Tuning
  limits") describe the budget and change with it.

### Expiry

Not scheduled ([#62](https://github.com/EthanY33/wirefan/issues/62), 6 h).
An operator can already end a key at a set time by scheduling
`wirefan keys revoke ID`, or the `DELETE /v1/keys/{id}` behind it, which
also closes its open sockets. Built-in expiry would add a schema change and
a background sweep to save that one call. A temporary key that nobody
remembers to revoke stays valid, as before.

`POST /v1/keys` accepts `expires_at` (RFC 3339) or `ttl_seconds`. An expired
key is refused at `/v1/connect` (401, `wirefan_upgrade_rejected_total{reason="expired"}`,
a new label value) and at `/v1/auth/sign` and `/v1/publish` (401). A helper
`func (k Key) Active(now time.Time) bool` (not revoked, not expired)
replaces the `RevokedAt` checks in `upgrade.go: ServeHTTP` and
`rest.go: checkSecret`. Because open sockets outlive the check, a sweep
goroutine started in `run` checks keys with an `expires_at` every 30 s and
closes their conns with 1008, reason `key expired`. The sweep goroutine is
added to `internal/server/leak_test.go`.

What to know before building it:

* The sweep can use `Hub.CloseKey`. An earlier version of this plan wanted
  the kick below for it, because `CloseKey` refuses the key for good. No
  route extends a key, so an expired one is as final as a revoked one, and
  expiry does not depend on "Stats and kick".
* A close reason has to be added in more than one place: `closeCauses` in
  `internal/conn/conn.go`, `realRegister` in `internal/metrics/prom.go`, the
  lists in `docs/PROTOCOL.md` section 8 and `docs/DEPLOY.md` section 9, and
  for `key expired` also `FINAL_CLOSE_REASONS` in `clients/js/src/index.ts`.
  Without the first two it is counted as `client`. Without the last one the
  JavaScript client dials again.
* The body of the 401 at `/v1/connect` should stay `invalid key`. It is the
  one answer on which the JavaScript client stops for good.

### Stats and kick

Not scheduled ([#63](https://github.com/EthanY33/wirefan/issues/63), 6 h).
A kick would not keep anybody out, because the JavaScript client dials again
about 300 ms after a server close, and the kick comes without a ban. The
connection counts per key would be useful, and nothing else has them (the
metrics leave out key ids on purpose), but nothing needs them yet. Today an
operator cannot see how many clients use a key before revoking it.

```
GET  /v1/keys/{id}/stats
200 { "id": "...", "connections": 42, "distinct_ips": 7, "subscriptions": 118 }

POST /v1/keys/{id}/kick?ip=203.0.113.9
POST /v1/keys/{id}/kick?socket_id=01HKQ8...
POST /v1/keys/{id}/kick
200 { "closed": 3 }
```

`Hub.KeyStats(keyID)` and `Hub.Kick(keyID, filter, code, reason)` walk the
conn set under the read lock. `Kick` closes matching conns with 1008, reason
`kicked`, and does not touch `closedKeys`, so the key keeps working for new
connections. Counters stay in process; usage is not persisted.

What to know before building it:

* The useful half can come back on its own, as one more field with the
  number of connections in `GET /v1/keys`.
* Kick by IP can use the address that reaches the conn since v1.1
  (`conn.Deps.IPKey`). That is the form the per-IP cap counts by, so an IPv6
  client is known by its /64 only. Kick by socket id needs no index. Both
  filters can scan the conn set as `CloseKey` does, once `trackedConn` has
  an accessor for each.
* `kicked` must stay out of `FINAL_CLOSE_REASONS` in the JavaScript client,
  so that a kicked client stays free to come back. The other lists named
  under "Expiry" need it.
* Both routes need the admin token, answer `404` for an unknown key, and go
  into `docs/PROTOCOL.md` section 13 and `docs/DEPLOY.md`. A kick belongs in
  the audit log, next to `key.revoke`.

## Protocol and API changes

| Change | Kind | Status |
| ------ | ---- | ------ |
| Optional `scopes` on `POST /v1/keys`, shown by `GET /v1/keys` | New request and response field | v1.1 |
| `POST /v1/keys/{id}/rotate` (admin listener), `previous_valid_until` in `GET /v1/keys` | New path and response field | v1.1 |
| Error code `FORBIDDEN_SCOPE` | New error code | v1.1 |
| Optional `rate_rps`, `rate_burst`, `expires_at`, `ttl_seconds` on `POST /v1/keys`; echoed by `GET /v1/keys` | New request and response fields | not scheduled |
| `GET /v1/keys/{id}/stats`, `POST /v1/keys/{id}/kick` (admin listener) | New paths | not scheduled |
| Close reasons `key expired` and `kicked` on code 1008 | New reasons on an existing code | not scheduled |
| `wirefan_upgrade_rejected_total{reason="expired"}` | New label value | not scheduled |

Every new column comes with a migration in `internal/store/migrate.go` that
runs on the first start.

## Compatibility impact

* `create` uses `DisallowUnknownFields`; a 1.0 server refuses the new fields
  with 400, which is the correct answer from an older server. A newer server
  accepts 1.0 requests unchanged.
* Every migrated key has `NULL` in the new columns and behaves exactly as
  before. `docs/COMPATIBILITY.md` "Data on disk" is kept: upgrades are
  automatic and transactional, and an older binary refuses the migrated
  database (the `preflight` guard). Going back therefore needs the snapshot
  that `deploy/deploy.sh` takes before an upgrade.
* Close code 1008 keeps its meaning (policy violation). The JavaScript
  client would treat `key expired` like `key revoked`, while `kicked`
  remains retryable.

## Task breakdown

| Order | Issue | Est. | Status |
| ----- | ----- | ---- | ------ |
| 1 | [#60](https://github.com/EthanY33/wirefan/issues/60) Per-key rate overrides | 8 h | not scheduled |
| 2 | [#61](https://github.com/EthanY33/wirefan/issues/61) Scopes and channel-prefix allowlists | 10 h | v1.1 |
| 3 | [#63](https://github.com/EthanY33/wirefan/issues/63) Stats and kick | 6 h | not scheduled |
| 4 | [#62](https://github.com/EthanY33/wirefan/issues/62) Expiry | 6 h | not scheduled |
| 5 | [#64](https://github.com/EthanY33/wirefan/issues/64) Secret rotation | 6 h | v1.1 |

None of the three that are left depends on another. #60 and #62 both append
a migration, so they cannot be built on two branches at once.

## Test plan

Shipped with v1.1:

* Migrations: `internal/store/migrate_test.go` upgrades every older version
  and a v0.2.0-shaped database, and `preflight` still refuses a newer one.
* Scopes: `internal/server/scopes_test.go` through the real upgrade handler,
  `TestScopes` in `internal/conn`, and a listen-only key in `FuzzHandle`.
* Rotation: `internal/server/rotate_test.go`, with both secrets during the
  grace, every refusal, and no secret or hash in a log line or in
  `GET /v1/keys`.

For the items that are not scheduled:

* Migrations: each new step passes an upgrade test from every older version,
  keys survive with `NULL` in the new columns, and `preflight` still refuses
  a newer schema.
* Rate overrides: a key created with `rate_rps=5` is limited to 5/s while a
  default key on the same server is not; a low-budget key cannot spend
  another key's tokens.
* Expiry: an expired key gets 401 at `/v1/connect`, `/v1/auth/sign` and
  `/v1/publish`; an open socket is closed with 1008 `key expired` within one
  sweep interval (test shortens the interval); keys without expiry are
  unaffected; no goroutine leak.
* Stats and kick: counts match a known set of connections; kick by key, IP
  and socket id closes exactly the matching sockets with 1008 `kicked`; the
  key then accepts new connections; endpoints require the admin token.

## Known gaps

* `wirefan keys create` has no option for scopes, `wirefan keys` has no
  rotate command, and the table of `wirefan keys list` does not show scopes
  (`--json` does). `docs/DEPLOY.md` section 6 has the `curl` requests.
* The `key.create` line in the audit log does not say which scopes the key
  got.

## Open questions

* Should per-key overrides also cover the per-conn limits, or only the
  shared key bucket? Only the key bucket is proposed, to keep the conn
  limits a server-wide safety floor.
* Expiry sweep interval: 30 s is proposed. A shorter interval costs a store
  scan per tick; an index on `expires_at` keeps that cheap if key counts
  grow.
