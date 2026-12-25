# 01. Abuse resistance

Epic label: `epic:abuse-resistance`. Estimate: 24 h, of which 9 h shipped
in v1.1 and 15 h are not scheduled.

## Goal

Make the public listener and the demo host resistant to the abuse that a
public, keyed demo attracts, without changing behavior for well-behaved
clients:

1. One source IP on a shared key cannot starve other IPs on that key.
   Shipped in v1.1 as a limit that an operator turns on.
2. `/v1/auth/sign` cannot be used as an unthrottled credential oracle, and
   only mints tokens a real subscribe could use. Not scheduled.
3. The demo VM's SSH, fail2ban, connection limits and systemd sandbox are
   captured in the repository and reproducible. The sandbox shipped in
   v1.1. The rest is not scheduled.

## Current state

* **One budget per key, with an optional limit per address inside it.**
  `internal/conn/handler.go: handlePublish` and `allowControl` charge the
  per-conn bucket and then, in `allowKey`, the bucket of the client address
  on that key and the bucket of the key. The address bucket is off unless
  `WIREFAN_KEY_IP_RATE` is set. Without it, a single visitor publishing at
  the per-conn limit across a few sockets drains the budget of a key that
  many people share, and everyone else gets `RATE_LIMITED`.
* **Sign is unthrottled.** `internal/server/rest.go: authKey`, which `sign`
  and `publish` share, runs `store.LookupKey` and a constant-time secret
  compare per request on the public listener with no limiter. A failed
  login there is neither logged nor counted. `internal/metrics/prom.go`
  `AuthFails` counts only failed subscribe tokens.
* **Sign does not check the socket.** `sign` checks only that `socket_id`
  parses as a ULID. `docs/PROTOCOL.md` section 4 and `docs/DESIGN.md`
  section 5.3 state that it does not check the socket belongs to a
  connection opened with the calling key. `internal/hub/hub.go` tracks conns
  in a set keyed by the conn (`trackedConn`) with no socket id accessor or
  index; `conn.Conn` holds `socketID`.
* **Host hardening is not in the repo.** `deploy/demo/` holds only its
  README and the egress cap (`egress-guard`, `egress-guard.service`,
  `egress-guard.timer` and `egress-shape.service`). `docs/DEPLOY.md` asks
  for a server with SSH key login (section 1) and opens `22/tcp` with ufw
  (section 3). Nothing captures sshd settings, fail2ban or host-level
  connection limits.
* **The systemd sandbox is in place.** `deploy/wirefan.service` runs
  wirefan without capabilities and with a system call filter, and CI runs
  the unit.

## Shipped in v1.1

### Per-IP sub-limit inside a key

[#45](https://github.com/EthanY33/wirefan/issues/45). With
`WIREFAN_KEY_IP_RATE` set, every client address (an IPv4 address, or an
IPv6 /64) may use only that much of a key's budget. Publish and control
frames pass the buckets in the planned order:

```
per-conn bucket  ->  per-(key, IP) bucket  ->  shared per-key bucket
```

A frame refused by an earlier bucket spends nothing from later ones. The
refused client gets `RATE_LIMITED` with a message of its own.
`docs/PROTOCOL.md` section 9 has the rules.

Built differently from the plan, or settled while building:

* It is set with the two environment variables only, like
  `WIREFAN_IP_CAP`. There are no `--key-ip-rate` and `--key-ip-burst`
  flags. `WIREFAN_KEY_IP_BURST` defaults to twice the rate.
* The address reaches the conn as `conn.Deps.IPKey`.
* This item added `wirefan_rate_limited_total` itself, with all three
  scopes (`conn`, `key_ip` and `key`), instead of waiting for the metrics
  item.
* The limit applies to every key, so the rate has to cover the busiest
  address of any of them. People behind one shared address share a bucket.
* It limits how many messages an address sends, not how large they are.
  `--max-frame-bytes` ([04-operability.md](04-operability.md)) limits the
  size.
* `POST /v1/publish` draws only on the key's bucket, because an app server
  sends everything from one address.

`deploy/demo/README.md` has the two values for the public demo and says
what to check before setting them.

### systemd sandbox

[#47](https://github.com/EthanY33/wirefan/issues/47).
`deploy/wirefan.service` got the missing directives, a system call filter
and `StateDirectory=wirefan` with mode 0700. `systemd-analyze security`
rates it 1.3 instead of 5.8, where lower is better (`docs/DEPLOY.md`, "The
systemd sandbox").

* `ProcSubset`, `TasksMax` and `LimitNOFILE` were left out. A comment in
  the unit says why.
* A system call that the filter blocks fails with `EPERM`. It does not kill
  the server.
* The check on a real Ubuntu 24.04 machine runs in CI. The `systemd-unit`
  job puts the unit under load with a filter that does kill the server, and
  it fails if the score gets worse.
* `provision.sh` still creates the state directory. A server that is
  already set up keeps its old unit until `provision.sh` runs on it again.

## Not scheduled

The issues of these three items are closed. Their design is kept here in
full, together with what turned up after it was written.

### Sign endpoint throttling

Not scheduled ([#44](https://github.com/EthanY33/wirefan/issues/44), 5 h),
because it would protect little. Key secrets are 32 random bytes
(`internal/auth/keys.go`), so guessing one is not practical. The admin
listener is on loopback by default. And `/v1/connect` does the same key
lookup with no limit, before its per-IP cap, so a limit on sign alone would
not protect the key store.

The design reuses `internal/ratelimit.Limiter`:

* **Failure limiter** keyed by client IP (`clientIP` and `trustedProxies`
  moved from `upgrade.go` into a small shared helper in `internal/server`).
  Default 10 per minute, burst 20. Charged only when credentials fail, so a
  correct app server never touches it. Applied to `requireAdmin` failures
  as well.
* **Success limiter** keyed by key id, configured by `WIREFAN_SIGN_RATE`
  (and `WIREFAN_SIGN_BURST`), unset by default, meaning unlimited.

A throttled request gets `429 Too Many Requests` with `Retry-After`. Counter
`wirefan_sign_requests_total{result="ok|bad_credentials|bad_request|throttled"}`
is part of this item. Nothing else adds it, so until then failed sign
requests stay invisible to an operator.

What to know before building it:

* `POST /v1/publish` is newer than this design and checks the same
  credentials. The failure limiter has to cover it too, which it does if it
  sits in `authKey`.
* `internal/store/sqlite.go: NewSQLite` sets no limit on the number of
  SQLite connections, so a flood of key lookups on any public endpoint can
  open many at once. This has not been measured. A `SetMaxOpenConns` call
  there would cover all of them better than this limiter does.
* An operator who sets a weak `WIREFAN_ADMIN_TOKEN` and also exposes the
  admin listener has no protection against guessing today. `docs/DEPLOY.md`
  section 9 says not to open that port to the internet. Each failed admin
  login writes one `admin.auth_failed` line, and only the journal's own rate
  limit (`LogRateLimitBurst` in `deploy/wirefan.service`) bounds how many.

### Sign socket binding

Not scheduled ([#43](https://github.com/EthanY33/wirefan/issues/43), 4 h),
because the checks would not stop a leaked secret from being used. Key ids
are public and channels are shared by all keys (`docs/PROTOCOL.md` section
6), so whoever holds a secret can open a socket with that same key and pass
both checks. A token for a closed socket is already useless, because every
connection gets a new id. What stops a leak is a new secret with `grace=0`,
or revoking the key (`docs/DEPLOY.md`, "Replace the secret of a key").
`docs/PROTOCOL.md` section 4 documents today's behavior, and 1.x keeps what
it documents. If keys ever become a boundary between tenants, this check
matters and should be reopened.

The design adds a socket-id index to the Hub:

```go
// in internal/hub/hub.go
type trackedConn interface {
    APIKeyID() string
    SocketID() string
    CloseFrame(code websocket.StatusCode, reason string)
    CloseNow()
}

func (h *Hub) LookupSocket(socketID string) (keyID string, ok bool)
```

The index is a `map[string]trackedConn` maintained in `Add` and `Remove`
under the existing lock. `sign` then applies two checks after credential
verification:

1. **Unknown or closed socket: always refused** with the existing `400`
   and body `bad request: socket_id is not a live socket`. Socket ids are
   ULIDs minted once per connection, `Hub.Add` runs before the `connected`
   frame announces the id, and a token is usable only by that socket, so a
   token for a socket that is not live could never be used. This extends
   the existing "only mint tokens that a real subscribe could use" rule in
   `sign` and uses a status code the endpoint already returns.
2. **Socket opened with a different key: refused when
   `--sign-same-key-only` is set** (default off in 1.x), with `403`. Some
   deployments may let browsers connect with one public key while an app
   server signs with another key, which 1.0 permits. Refusing that by
   default would change the meaning of a documented endpoint, so in 1.x it
   is opt-in, and the demo would turn it on.

What to know before building it:

* Signing for another key's socket is now the recommended setup.
  `docs/DEPLOY.md` ("A key that can only listen") has the page connect with
  a key that may only listen, while the app server signs with its own key.
  The second check can therefore only ever be an option. An earlier version
  of this plan named it as a default for 2.0. That would break this setup,
  so it is no longer a candidate.
* The kick endpoint in [03-key-management.md](03-key-management.md) does
  not need this index. It can scan the conn set, as `Hub.CloseKey` does.

### Demo host hardening

Not scheduled ([#46](https://github.com/EthanY33/wirefan/issues/46), 6 h),
because it covers a single server, adds fail2ban and nftables rules to
maintain, and no abuse has been seen that calls for them. The demo already
caps connections per address (`WIREFAN_IP_CAP=60`) and outgoing traffic
(`deploy/demo/README.md`).

The design is a new idempotent script `deploy/demo/ssh-hardening.sh`,
written in the style of `deploy/provision.sh`:

* `/etc/ssh/sshd_config.d/50-wirefan.conf`: `PasswordAuthentication no`,
  `PermitRootLogin no`, `KbdInteractiveAuthentication no`, `MaxAuthTries 3`,
  `AllowUsers <deploy user>`. Validated with `sshd -t` before reload.
* fail2ban jails for `sshd` and for repeated 4xx on `/v1/connect` from the
  Caddy access log.
* `unattended-upgrades` for security updates.
* `deploy/demo/nftables.conf`: per-source-IP new-connection rate and
  concurrent-connection limits on 443 and a SYN meter, set above the
  application's `WIREFAN_IP_CAP` so the app-level cap stays the precise
  control.
* Documentation of the GCP option to replace public 22 with an IAP-only
  firewall rule (source `35.235.240.0/20`) and its convenience cost.

Explicit non-goal, to be stated in `deploy/demo/README.md`: none of this
stops a distributed flood that saturates the VM's network link.

What to know before building it:

* A mistake locks the operator out of the server. Keep a second SSH session
  open while applying it, write down beforehand how to roll it back, and
  try the script on a throwaway VM first.
* `deploy/Caddyfile` has no `log` directive, so the second fail2ban jail has
  no access log to read until one is added.
* The repository cannot show how sshd is set up on the live demo. On the
  server, `sudo sshd -T | grep -E 'passwordauthentication|permitrootlogin'`
  does. If password login turns out to be on, turn it off directly. That
  does not need this item.
* The shellcheck step in `.github/workflows/ci.yml` covers `scripts/*.sh`,
  `deploy/*.sh` and two files by name. A script in `deploy/demo/` has to be
  added to that list.

## Protocol and API changes

| Surface | Change | Default | Status |
| ------- | ------ | ------- | ------ |
| Env `WIREFAN_KEY_IP_RATE`, `WIREFAN_KEY_IP_BURST` | New | unset (off) | v1.1 |
| Metric `wirefan_rate_limited_total{scope, op}` | New, with the scope `key_ip` | | v1.1 |
| Env `WIREFAN_SIGN_RATE`, `WIREFAN_SIGN_BURST` | New | unset (unlimited) | not scheduled |
| Flag `--sign-same-key-only` | New | off | not scheduled |
| `POST /v1/auth/sign` | `400` for a socket id that is not live; `429` with `Retry-After` when throttled; `403` for a cross-key socket when `--sign-same-key-only` is set | | not scheduled |
| Admin `/v1/keys*` | `429` after repeated failed admin auth from one IP | | not scheduled |
| Metric `wirefan_sign_requests_total{result}` | New | | not scheduled |

Example of the per-IP refusal, same shape as every `RATE_LIMITED`:

```json
{
  "type": "error",
  "code": "RATE_LIMITED",
  "message": "too many requests from this address for this API key",
  "op": "publish",
  "channel": "demo"
}
```

## Compatibility impact

All additions are allowed in a 1.x minor by `docs/COMPATIBILITY.md`: new
env vars, a new flag, a new metric and label value. The sign responses that
are not scheduled cover conditions in which no legitimate app server can
be: a socket that is not live, a flood of bad credentials, an
operator-configured rate. The cross-key refusal, which a legitimate
deployment does hit, has to stay opt-in.

## Task breakdown

| Order | Issue | Est. | Status |
| ----- | ----- | ---- | ------ |
| 1 | [#43](https://github.com/EthanY33/wirefan/issues/43) Sign socket binding | 4 h | not scheduled |
| 2 | [#44](https://github.com/EthanY33/wirefan/issues/44) Sign endpoint throttling | 5 h | not scheduled |
| 3 | [#45](https://github.com/EthanY33/wirefan/issues/45) Per-IP sub-limit inside a key | 6 h | v1.1 |
| 4 | [#47](https://github.com/EthanY33/wirefan/issues/47) systemd sandbox | 3 h | v1.1 |
| 5 | [#46](https://github.com/EthanY33/wirefan/issues/46) Demo host hardening | 6 h | not scheduled |

None of the three that are left depends on another. The kick endpoint in
[03-key-management.md](03-key-management.md) can use the address that #45
passes to the conn.

## Test plan

Shipped with v1.1:

* Per-IP sub-limit: `TestOneAddressCannotStarveSharedKey` and
  `TestAddressRefusalSpendsNoKeyBudget` in `internal/conn`,
  `TestKeyIPLimitCountsIPv6By64` in `internal/server`, and
  `TestParseKeyIPLimit` and `TestKeyIPLimitReachesConns` in `cmd/wirefan`.
* Sandbox: the `systemd-unit` job in `.github/workflows/ci.yml`.

For the items that are not scheduled:

* `internal/hub`: `LookupSocket` returns the key for a live socket, and
  nothing after `Remove`; concurrent `Add`/`Remove`/`LookupSocket` under
  `-race`.
* `internal/server/rest_test.go`: sign for a live socket on the same key
  (200), an unknown socket (400), a closed socket (400), a cross-key socket
  with and without `--sign-same-key-only` (403 / 200).
* Sign throttling: 25 bad-credential requests from one IP produce 429 with
  `Retry-After`; requests from another IP are unaffected; X-Forwarded-For
  is honored only from `WIREFAN_TRUSTED_PROXIES`.
* `internal/server/leak_test.go` still passes; limiter maps are bounded by
  the existing ttl eviction.
* Host: `sshd -t` passes before reload; password and root SSH fail on a
  rebuilt test VM; fail2ban bans after repeated failures; a single-IP
  `cmd/loadtest` run at the documented cap is not dropped by nftables.

## Known gaps

* CI runs the systemd unit on amd64 only. On arm64 the filter could block a
  system call that nobody has seen fail. `docs/DEPLOY.md` ("The systemd
  sandbox") says how to turn the filter off.

## Open questions

* Should the per-IP sub-limit default to a fraction of the key budget
  (for example half) once it has run on the demo for a while, instead of
  off? That would be a change of default and so waits for 2.0.
* IAP-only SSH removes direct access from a laptop without `gcloud`. Keep
  public 22 with fail2ban as the documented default and IAP as an option,
  or the reverse?
