# wirefan architecture

> Developer onboarding for **navigating the code**. For *why* decisions
> were made, see [`docs/DESIGN.md`](./docs/DESIGN.md). For the on-the-wire
> contract, see [`docs/PROTOCOL.md`](./docs/PROTOCOL.md). For what 1.x
> promises not to break, see [`docs/COMPATIBILITY.md`](./docs/COMPATIBILITY.md).
> For perf numbers, see [`docs/BENCHMARKS.md`](./docs/BENCHMARKS.md).
>
> This file answers: "I just cloned the repo; where do I look?"

---

## Quickstart for contributors

```bash
git clone https://github.com/EthanY33/wirefan && cd wirefan
go build ./...                            # sanity check; a working binary needs cgo (sqlite driver)
make build                                # -> bin/wirefan, version stamped from git describe
make test                                 # full suite (includes a 65 s keepalive test)
go test -short ./...                      # same, minus that test
make test-race                            # race-detector pass
./bin/wirefan --dev --allowed-origins='*' # public :8080, admin 127.0.0.1:6060
```

`--allowed-origins` is required; `'*'` is only accepted together with
`--dev`. The admin Bearer token is never printed: unless
`WIREFAN_ADMIN_TOKEN` is set, first boot writes it to `var/admin.token`
(or `$WIREFAN_STATE_DIR/admin.token`) and later boots reuse it; see
`cmd/wirefan/main.go: resolveAdminToken`. `wirefan keys` finds it in the
same places and mints an API key against the admin listener:

```bash
./bin/wirefan keys create --name dev
# id      01...    (a ULID)
# secret  ...      (64 hex chars, shown once)
```

Open a WebSocket with `websocat` and play with the protocol:

```bash
KEY=01...                       # the id from above
websocat "ws://localhost:8080/v1/connect?key=$KEY"
> {"type":"subscribe","channel":"chat"}
> {"type":"publish","channel":"chat","data":{"hello":"world"}}
```

Or let wirefan do the talking. With the secret in `WIREFAN_KEY_SECRET`, these
two also work on `private-` and `presence-` channels:

```bash
./bin/wirefan tail --key $KEY chat                         # prints one event per line
./bin/wirefan publish --key $KEY chat '{"hello":"world"}'  # in another terminal
```

The bundled demo client lives at `http://localhost:8080/?key=<id>`
(served from `web/embed.go`).

---

## Repo map

```
wirefan/
├── cmd/
│   ├── wirefan/        main entry: flags (parseFlags), wiring (run), signal handling; the commands
│   │                   `wirefan db` (db.go), `keys` (keys.go), `tail` and `publish` (channel.go)
│   └── loadtest/       standalone load generator driven by scripts/bench.sh
├── internal/
│   ├── auth/           API-key secret gen/hash, HMAC subscribe tokens, jti replay cache
│   ├── conn/           WS Conn lifecycle: pumps, keepalive, message router, backpressure policies
│   ├── fanout/         Broadcast strategies (inline per-conn, sharded worker pool)
│   ├── hub/            Live-conn set (Drain, CloseKey), channel Subscribe/Broadcast, stats publisher
│   ├── metrics/        Prometheus collectors
│   ├── ratelimit/      Per-key token-bucket limiter with background GC
│   ├── registry/       name → *Channel map (sync.Map and sharded impls), empty-channel sweep
│   ├── server/         HTTP servers and muxes, /v1/health, /v1/ready, REST handlers, WS upgrade handler
│   └── store/          API-key persistence (memory + SQLite with versioned migrations, backup and check)
├── clients/js/         @wirefan/client TypeScript SDK (own 0.x version, own tests)
├── web/                Embedded demo client (go:embed); wirefan-client.js is a vendored build of clients/js
├── deploy/             provision.sh, deploy.sh, systemd unit, Caddyfile, Dockerfile, .env.example
├── docs/               DESIGN, PROTOCOL, COMPATIBILITY, DEPLOY, BENCHMARKS; img/ (images, including
│                       the README diagrams), profiles/ (pprof text), superpowers/ (original spec + plan)
├── results/            Raw benchmark output and pprof captures behind docs/BENCHMARKS.md
├── scripts/bench.sh    Benchmark driver (used by `make bench`)
├── scripts/check.sh    The checks a change has to pass, minus the slow ones CI adds
├── .github/workflows/  ci.yml (Go build/test/lint, govulncheck, JS client, systemd unit),
│                       fuzz.yml (fuzz targets, 60 s each), release.yml (tag -> binaries)
└── Makefile            build / test / test-race / lint / clean / loadtest / bench-image / bench / release-local / docs-sync
```

There is no tracing. The OpenTelemetry hook was removed for 1.0 (it was
only ever called with an empty endpoint); that is a deliberate divergence
from locked-in feature 7 of the spec in `docs/superpowers/specs/`, which
called for an `--otel-endpoint` flag. Observability is Prometheus
`/metrics`, `log/slog` and pprof.

Top-level files of note:

- `go.mod`: module path is `github.com/EthanY33/wirefan`. Its
  `toolchain` line makes the go command build with at least that Go
  release, downloading it when the installed Go is older.
- `Makefile`: every contributor command is in here; if you find yourself
  typing a long `go ...` invocation more than once, add a target. GNU
  make is not on PATH in Git Bash on Windows, so the comments give the
  direct commands.
- `CHANGELOG.md`: `release.yml` builds the release notes from the
  `## [x.y.z]` section matching the tag and fails without one.
- `CONTRIBUTING.md`, `SECURITY.md`, `LICENSE` (MIT).

---

## Request lifecycle

A client connects, subscribes, then publishes. Here is the path through
the code, with file:symbol landmarks (symbols survive refactors; line
numbers do not).

**Boot.**

1. `cmd/wirefan/main.go: main`: sets up the SIGINT/SIGTERM-cancelable
   context. If the first argument is exactly the name of a command (`db`,
   `keys`, `tail` or `publish`), it runs that command and exits. Otherwise it
   calls `parseFlags` (`--version` prints and exits) and applies `--log-level`
   and `--log-format` (`setupLogging`).
2. `cmd/wirefan/main.go: run`: opens the store, resolves the admin token,
   generates the per-boot token-signing secret, picks the registry, the
   backpressure policy and the fanout from their flags, builds the per-key
   rate limiter from `--key-rate` and `--key-burst` (and, if
   `WIREFAN_KEY_IP_RATE` is set, the one per client address on a key:
   `parseKeyIPLimit`), the `hub.Hub` and the server. It starts
   `hub.PublishStatsLoop` (a `_wirefan-stats` event every 5 s, sent with
   `hub.Broadcast` directly, not through the fanout) and
   `registry.SweepLoop` (removes channels with no subscribers once a
   minute), then calls `Server.Run`.
3. `internal/server/server.go: New`: calls `metrics.Register` and
   registers routes. Public mux: `/v1/health`, `GET /v1/ready`,
   `POST /v1/auth/sign`, `POST /v1/publish`, WS at `/v1/connect`, and the
   embedded demo at `/`. Admin mux (separate listener, `--admin-addr`, default
   `127.0.0.1:6060`): `/v1/keys`, `/metrics`, `/debug/pprof/*`. Only the
   `/v1/keys` routes check the admin token; the rest rely on the listener
   being loopback or internal. The public `http.Server` gets
   `ConnContext: conn.WithNetConn`, so `conn.Run` can reach the TCP
   connection under each WebSocket.
4. `internal/server/server.go: Server.Run`: starts both `http.Server`s
   and a once-a-minute sweep of the token replay cache, then blocks until
   ctx is canceled or a listener fails.

**Connect.**

5. `internal/server/upgrade.go: UpgradeHandler.ServeHTTP`: looks up the
   `?key=` API key (401 if missing, unknown or revoked), applies the
   per-IP connection cap (`defaultIPCap`, overridable via
   `WIREFAN_IP_CAP`; IPv6 clients count per /64, see `ipCapKey`; 429),
   upgrades via `coder/websocket` (which enforces `--allowed-origins`),
   mints a ULID `socket_id`, and hands off to `conn.Run`, along with the
   scopes of the key and the client address the cap counted by.
6. `internal/conn/conn.go: Run`: builds the `Conn` with its per-conn rate
   limiters and a send queue sized by its `Limits`, and registers it with
   the Hub (`Hub.Add` refuses a conn whose key `Hub.CloseKey` already
   closed, and Run sends it that close). It queues the `connected` hello
   frame, then spawns `writePump` and `readPump`
   (`internal/conn/pumps.go`). When a pump returns, or a slow-consumer
   close fires (step 11), Run stops both pumps, closes the socket,
   unsubscribes the conn from every channel and counts why it ended
   (`closeReason`).

**Subscribe / publish.**

7. `internal/conn/pumps.go`: `readPump` reads each message on the run
   context (at most `--max-frame-bytes`, no per-read deadline) and calls
   `c.handle`. `writePump` writes queued frames and pings every
   `pingInterval` (30 s); a pong not back within `pongWait` (10 s) ends
   the conn.
8. `internal/conn/handler.go: handle`: decodes the frame, checks the
   channel of a subscribe, unsubscribe or publish with
   `ValidateChannelName`, and dispatches on `type`:
   - `subscribe` → `handleSubscribe`. Rejects reserved `_*` channels
     except the read-only `_wirefan-stats` carve-out, and channels that the
     scopes of the key leave out. Charges the per-conn control bucket, then
     the shared ones (`allowControl`, `allowKey`): the client address's on
     that key, if that limit is on, and the key's.
     A channel the conn already holds is acked without a token.
     `private-*` and `presence-*` channels (`ChannelRequiresAuth`) need a
     socket-bound HMAC token, verified by `auth.VerifyTokenAgainst`
     (jti replay cache). Caps channels per conn at
     `Limits.MaxChannelsPerConn` (`internal/conn/conn.go`). Calls
     `registry.GetOrCreate` then `hub.Subscribe`, which applies the cap on
     subscribers per channel, retrying if the sweep deleted the channel in
     between.
   - `publish` → `handlePublish`. Rejects reserved `_*` channels and what
     the scopes of the key do not allow, requires prior subscription,
     charges the per-conn publish bucket, then the shared ones (`allowKey`),
     and ends in `Publish`, which counts the event, encodes it with
     `marshalFrame` (ULID `id`, no HTML escaping) and calls
     `Fanout.Broadcast`. If the publish has a `ref` (`publishRef`), the
     publisher then gets a `published` frame with that `id`.
   - `unsubscribe` → `handleUnsubscribe`. Charges the same buckets as
     subscribe, drops the subscription and acks.

   Errors answering these three frames carry `op` and `channel`, and the
   `ref` of a publish (`sendOpError`; `channel` is left out when it is over
   128 bytes). `BAD_JSON` and `BAD_TYPE` carry none of them.

   An app server can also publish without a connection.
   `internal/server/rest.go: publish` (`POST /v1/publish`) checks the key's
   secret before and after it reads the body (`authKey` and `recheckKey`, as
   `sign` does), then the body and the key's scopes, charges only the key's
   bucket, finds the channel with `registry.Lookup` and ends in the same
   `conn.Publish`.

**Fanout.**

9. `internal/fanout/perconn.go` (default): inline `hub.Broadcast` on
   the publisher's own read goroutine, or on that of the HTTP request. Zero
   extra hops.
10. `internal/fanout/sharded.go`: fixed pool of `GOMAXPROCS` workers; a
    broadcast is queued to the worker picked by a hash of the channel
    name, so one channel always uses the same worker.
11. `internal/hub/channel.go: Broadcast` snapshots the subscriber set
    under `SubsMu.RLock`, then calls `Subscriber.Send([]byte)` on each.
    For a `Conn`, `Send` runs the backpressure `Policy`
    (`internal/conn/policy.go: Policy`); on `ErrSlowConsumer` it counts
    a drop and signals `Run`, which closes the conn with WebSocket code
    1008 before stopping the pumps. The two drop policies never return it:
    they count what they drop themselves, and the conn stays open.

**Key revoke.**

12. `internal/server/rest.go: revoke` (`DELETE /v1/keys/{id}`): marks
    the key revoked in the store, then `Hub.CloseKey` closes every live
    conn opened with it (1008, `key revoked`) in background goroutines
    and bars the key from `Hub.Add` for the life of the process.

**Shutdown.**

13. SIGTERM cancels the root ctx. `Server.Run` flips `/v1/health` to
    503 (from then on `/v1/connect` and `/v1/publish` also answer 503)
    and calls `Hub.Drain` (`internal/hub/hub.go: Drain`) with a 30 s
    limit: it bars `Hub.Add` so a reconnecting client cannot slip in,
    sends 1001 `shutdown` to every tracked conn concurrently,
    waits for them to deregister, and force-closes (no close frame) any
    still open when the limit passes. Run then shuts down the admin
    listener, then the public one (5 s each; whatever HTTP requests are
    still open then are closed, not reported as an error), closes the fanout (the sharded pool
    finishes its queued broadcasts), and returns. `run`'s deferred calls
    then close the rate limiters and the store.

### Where each metric is recorded

All collectors are declared in `internal/metrics/prom.go`. The names
are frozen for 1.x ([`docs/COMPATIBILITY.md`](./docs/COMPATIBILITY.md));
only counters end in `_total`.

| Metric | Type | Recorded in |
| ------ | ---- | ----------- |
| `wirefan_connections` | gauge | `internal/conn/conn.go: Run` |
| `wirefan_channels` | gauge, read at scrape time | `registry.Len`, installed by `metrics.SetChannelSource` in `cmd/wirefan/main.go: run` |
| `wirefan_messages_published_total` | counter | `internal/conn/handler.go: Publish` |
| `wirefan_broadcast_latency_seconds` | histogram | `Publish`, around `Fanout.Broadcast` |
| `wirefan_messages_dropped_total{reason}` | counter | `internal/conn/handler.go: Conn.Send` (`slow_consumer`), `internal/conn/policy.go` (`drop_oldest`, `drop_newest`) |
| `wirefan_upgrade_rejected_total{reason}` | counter | `internal/server/upgrade.go: ServeHTTP` (`bad_key`, `store_error`, `phantom_cap`, `draining`) |
| `wirefan_auth_failures_total` | counter | `internal/conn/handler.go: handleSubscribe` |
| `wirefan_rate_limited_total{scope, op}` | counter | `internal/conn/handler.go: sendRateLimited` (`conn`, `key_ip`, `key`; `publish`, `control`), `internal/server/rest.go: publish` (`key`; `publish`) |
| `wirefan_conn_closed_total{reason}` | counter | `internal/conn/conn.go: Run`, from the first `setCloseCause` call (`message_too_big`, `slow_consumer`, `key_revoked`, `shutdown`, `liveness`, `write_timeout`), or `client` without one |

`metrics.SnapshotBasic` reads the same collectors for the
`_wirefan-stats` payload.

### Cross-package seams

- `conn.ValidateChannelName` and `conn.ChannelRequiresAuth` are the
  channel rules shared by the WS handler and `POST /v1/auth/sign`
  (`internal/server/rest.go: sign`, which also requires `socket_id` to
  be a ULID). `POST /v1/publish` (`publish` in the same file) shares
  `conn.ValidateChannelName` and `conn.ChannelReserved`.
- `conn.Publish` is what a publish on a WebSocket and `POST /v1/publish`
  have in common, so that subscribers get the same frame from both. Its
  channel is nil if the registry has none with that name.
- `auth.Scopes` is what an API key may do. It comes from the store with the
  key, and `UpgradeHandler` passes it on in `conn.Deps`. Nil means full access,
  so a step on the way that loses it opens the key up. Four handlers check it:
  `handleSubscribe` and `handlePublish` in `internal/conn/handler.go`, `sign`
  and `publish` in `internal/server/rest.go`.
- `conn.WithNetConn` is the `http.Server.ConnContext` hook `server.New`
  installs.
- `hub.Hub`: `Add` returns `(websocket.CloseError, bool)`, false plus the
  close to send when `Drain` has started (1001) or `CloseKey` already ran
  for the conn's key; `Remove`;
  `Len`; `CloseKey(keyID, code, reason)` returns how many conns it
  closed; `Drain(ctx, grace)`. Tracked conns implement the unexported
  `trackedConn` interface (`APIKeyID`, `CloseFrame`, `CloseNow`), which
  `*conn.Conn` provides.
- `server.NewRestHandler(RestDeps)` takes the Hub so a revoke can close
  live conns, and the registry, the fanout and the per-key limiter for
  `POST /v1/publish`.
- `registry.Registry` includes `CompareAndDelete`, which `Sweep` uses to
  remove an empty channel while holding its `SubsMu`.

---

## Where to look when

| Goal                                | File                                                  |
| ----------------------------------- | ----------------------------------------------------- |
| Add a new client→server message     | `internal/conn/handler.go` (extend `incoming` + `handle`) |
| Add a new HTTP route                | `internal/server/rest.go` (`RegisterPublic` / `RegisterAdmin`), or `server.go: New` for top-level |
| Tune backpressure / write a Policy  | `--slow-consumer-policy` (`cmd/wirefan/main.go: newPolicy`); `internal/conn/policy.go` |
| Tune the per-key rate limit         | `--key-rate`, `--key-burst` (`cmd/wirefan/main.go: parseFlags`; the limiter is built in `run`) |
| Limit one client address on a key   | `WIREFAN_KEY_IP_RATE`, `WIREFAN_KEY_IP_BURST` env (`cmd/wirefan/main.go: parseKeyIPLimit`; charged in `internal/conn/handler.go: allowKey`) |
| Tune the per-conn rate limits       | `--conn-publish-rate`, `--conn-publish-burst`; for subscribes and unsubscribes `defaultConnControlRate` and `Limits.controlBurst` in `internal/conn/conn.go` |
| Change keepalive timing             | `internal/conn/conn.go`: `pingInterval`, `pongWait` (package vars; there is no read deadline) |
| Add a Prometheus metric             | `internal/metrics/prom.go` (declare the collector and add it to `realRegister`, with every label value it can have) |
| Modify the wire format              | `internal/conn/handler.go` **and update `docs/PROTOCOL.md`**; check `docs/COMPATIBILITY.md` first |
| Encode a new outbound frame         | `internal/conn/handler.go: marshalFrame` (no HTML escaping)  |
| Tweak resource limits (channels/subs)| `--max-channels-per-conn`, `--max-subscribers-per-channel`, `--max-frame-bytes`; channel-name cap `maxChannelNameLen` in `handler.go` |
| Add a limit an operator can set     | `internal/conn/conn.go: Limits`, `WithDefaults`; `limitFlags` in `cmd/wirefan/main.go: parseFlags`; the tables in `docs/PROTOCOL.md` §9 and `docs/DEPLOY.md` ("Tuning limits") and the list in `docs/COMPATIBILITY.md` |
| Change the IP phantom-conn cap      | `WIREFAN_IP_CAP` env (`internal/server/upgrade.go: defaultIPCap`, `ipCapKey`) |
| Swap fanout strategy                | `--fanout=per-conn\|sharded` (`cmd/wirefan/main.go: newFanout`) |
| Swap registry impl                  | `--registry=sync-map\|sharded` (`cmd/wirefan/main.go: newRegistry`) |
| Swap store backend                  | `--store=sqlite\|memory`, `--db-path` (`cmd/wirefan/main.go: openStore`) |
| Change the key-database schema      | `internal/store/migrate.go: migrations` (append-only, contiguous versions) |
| Change `wirefan db backup` or `check` | `internal/store/maintenance.go`; arguments and output in `cmd/wirefan/db.go` |
| Change `wirefan keys`               | `cmd/wirefan/keys.go`, a client of the admin API; it never opens the key database |
| Change `wirefan tail` or `publish`  | `cmd/wirefan/channel.go`, a client of the public API, as a browser is |
| Add a command (`wirefan <name>`)    | the switch in `cmd/wirefan/main.go: main`, a line in `commandHelp`, and `docs/COMPATIBILITY.md`; `cmd/wirefan/command.go` has what commands share |
| Add an admin REST endpoint          | `internal/server/rest.go: RestHandler.RegisterAdmin` (wrap it in `requireAdmin`; if it changes something, log it with `audit`) |
| Modify shutdown behavior            | `internal/server/server.go: Server.Run` + `internal/hub/hub.go: Drain` |
| Modify what a key revoke does       | `internal/server/rest.go: revoke` + `internal/hub/hub.go: CloseKey` |
| Change how a key gets a new secret  | `internal/server/rest.go: rotate`, `rotateGrace`, and `checkSecret` for which secrets work; `RotateSecret` in both stores |
| Add a reason for the server to close a conn | `internal/conn/conn.go: closeCauses`, `internal/metrics/prom.go: realRegister`; the reasons are listed in `docs/PROTOCOL.md` §8 and `docs/DEPLOY.md` §9 |
| Sign HMAC channel tokens            | `internal/auth/token.go` (MAC layout in `macPayload`)  |
| Limit something else per API key    | `internal/auth/scopes.go: Scopes`, `ParseScopes`; `parseScopes` in `internal/server/rest.go` checks those of a new key; the four handlers under "Cross-package seams"; `docs/PROTOCOL.md` §13.2 |
| Change `POST /v1/publish`           | `internal/server/rest.go: publish`, `parsePublish`; what it shares with a publish on a WebSocket is `internal/conn/handler.go: Publish` |
| Edit the demo client UI             | `web/index.html`, `web/client.js`, `web/diagram.js` (live fanout diagram), `web/styles.css`; a new file also goes on the `//go:embed` line in `web/embed.go` |
| Change the JS client                | `clients/js/src/index.ts`, then `npm run vendor:web` to regenerate `web/wirefan-client.js` (CI fails if it is stale) |

---

## Test layout

Tests live next to the code they cover (`*_test.go`). Highlights:

- `internal/server/leak_test.go`: goroutine-leak proof.
  `TestNoGoroutineLeakAfterChurn` opens and closes 1,000 WS conns under
  each fanout and asserts `runtime.NumGoroutine` comes back within a
  small tolerance (30) of baseline; `TestNoGoroutineLeakAfterHubCloses`
  does the same with 100 conns each for `Hub.CloseKey`, `Hub.Drain` and
  conns refused at `Hub.Add`. Run one alone:
  ```bash
  go test -run TestNoGoroutineLeakAfterChurn ./internal/server -v
  ```
- `internal/server/shutdown_test.go`: `Hub.Drain` closes all conns,
  returns within its ctx when peers never read, and frees the socket of a
  peer stalled mid-frame.
- `internal/server/health_test.go`: `/v1/health` 200, and 503 while
  draining; `/v1/ready` also 503 when the key store cannot answer.
- `internal/server/rest_test.go`: key admin, revoke closing live conns,
  `/v1/auth/sign` input checks.
- `internal/server/publish_test.go`: `POST /v1/publish` on a server built by
  `New`, under both fanouts: the same event as from a WebSocket, each refusal,
  a key that is stopped while the body arrives (for `/v1/auth/sign` as well),
  the rate limit it shares with connections, channels that come and go, and a
  burst that a reading subscriber survives.
- `internal/server/scopes_test.go`: keys that may only listen or use only some
  channels, from the admin API to a WebSocket and to the requests of an app
  server, and the scopes that are refused.
- `internal/server/rotate_test.go`: which secrets of a key work after a rotate
  and until when, the rotates that are refused, and that open sockets and signed
  tokens outlive one.
- `internal/server/audit_test.go`: the log lines for admin events, and that
  they hold no secret or token.
- `internal/server/upgrade_test.go`: key check, trusted proxies and
  `X-Forwarded-For`, per-IP cap and per-address rate limit (IPv6 by /64), and
  how many failed upgrades are logged.
- `internal/server/auth_refusal_test.go`: the refusing side of the
  credential checks (wrong secret, revoked key, wrong admin token,
  disallowed Origin, replayed token), and which refusals a page on another
  origin can read.
- `internal/server/server_test.go`: request read and response write
  timeouts on the listeners New builds, and WebSockets outliving them.
- `internal/server/store_error_test.go`: a key store read failure answers
  503, not 401, on /v1/connect and /v1/auth/sign.
- `internal/conn/handler_test.go`: protocol message dispatch, tokens, key
  scopes, limits, slow readers under each policy, error-frame `op`/`channel`,
  the answer to a publish with a `ref`, payloads not inflated by escaping.
- `internal/conn/handler_fuzz_test.go`: `FuzzHandle`, arbitrary client
  messages into `handle`, on a key with full access and on one that may only
  listen, and the rules for every frame that comes out.
- `internal/conn/limits_test.go`: a client running into each limit an
  operator can set, and the send queue holding the largest burst they allow.
- `internal/conn/metrics_test.go`: each refusal by a rate limit counted
  once, under the limit that refused it, and each ended conn once, under
  the reason that ended it. One case waits out a 5 s limit inside
  coder/websocket.
- `internal/conn/pumps_test.go`: keepalive.
  `TestKeepaliveIdleReaderOutlivesOldCutoff` runs for 65 s at the
  production timers; `-short` skips it.
- `internal/conn/conn_test.go`: `Run` teardown (oversize message, key
  closed before `Hub.Add`, close handshake stalled mid-frame).
- `internal/conn/policy_test.go`: backpressure policies in isolation, and
  what each one counts as dropped.
- `internal/conn/sendqueue_test.go`: send queue frame and byte bounds.
- `internal/fanout/*_test.go`: each fanout impl has its own tests (the
  leak test in `internal/server` runs under both).
- `internal/hub/*_test.go`: `Drain`, `CloseKey`, `Add` refusal, channel
  subscribe/broadcast, stats loop.
- `internal/registry/*_test.go`: both registry impls share one suite
  (`runRegistryTests`); `sweep_test.go` covers the sweep.
- `internal/store/*_test.go`: memory and SQLite share one suite
  (`runStoreTests`); `migrate_test.go` covers the migration runner, upgrades
  from every earlier schema, and refusing a newer or foreign database;
  `maintenance_test.go` covers backups of a live and a closed database, and
  what check refuses.
- `internal/metrics/prom_test.go`: exposition names and help text, stats
  snapshot.
- `internal/ratelimit/limiter_test.go`: bucket math + GC eviction.
- `internal/auth/{keys,scopes,token}_test.go`: secret hashing, what scopes
  allow and which ones are refused, HMAC tokens, field-shift forgery,
  non-canonical jti.
- `internal/auth/token_fuzz_test.go`: tokens with one byte changed, one
  token used 64 times at once, `FuzzVerifyToken`.
- `cmd/wirefan/main_test.go`: flag parsing, `--version`, log level and
  format, boot and clean exit, SQLite keys surviving a restart, the limit
  flags and the per-address limit from the environment on a live connection.
- `cmd/wirefan/db_test.go`: `wirefan db` messages and exit status, also as
  a process of its own, and that a missing database creates nothing.
- `cmd/wirefan/keys_test.go`: `wirefan keys` against a server started
  through `run`, refused and missing admin tokens, and that the token never
  goes to a proxy.
- `cmd/wirefan/channel_test.go`: `wirefan tail` and `wirefan publish` against
  a server started through `run`, with either fanout, and against scripted
  servers for what a real one seldom does.
- `cmd/loadtest/main_test.go`: runs the load generator as its own process
  against a real upgrade handler and checks its exit codes 0, 2, 3, 5, 6
  and 7 and its `SUMMARY` line. Also checks that a blocked publisher catches
  up without skipping a publish.
- `cmd/loadtest/hist_test.go`: the load generator's latency histogram against
  an exact sort of a million samples.
- `clients/js/test/`: unit tests plus an end-to-end suite against a real
  server binary (`WIREFAN_BIN`, or `wirefan`/`wirefan.exe` at the repo
  root; skipped with a notice otherwise).
- `clients/js/test/demo-page.test.ts`: the embedded demo page in a real
  Chrome, against the same binary: connecting, a pulse between two visitors,
  the publish cap, a revoked key, the per-IP cap, a server restart. Runs only
  with `WIREFAN_BROWSER_TEST=1`, which CI sets.

Run subsets:

```bash
make test                         # everything
make test-race                    # everything, -race
go test -short ./...              # everything except the 65 s keepalive test
go test ./internal/conn/...       # one package tree
go test -run TestSubscribe ./...  # by name
cd clients/js && npm ci && npm test
# the demo page in Chrome, from the repo root
go build ./cmd/wirefan && WIREFAN_BROWSER_TEST=1 npm --prefix clients/js test -- test/demo-page.test.ts
```

---

## Build artifacts

`bin/` holds local binaries, `dist/` holds release builds:

- `bin/wirefan`: the server. Built by `make build`.
- `bin/loadtest`: the load generator. Built by `make loadtest`.
- `dist/wirefan_<version>_linux_{amd64,arm64}` and `dist/SHA256SUMS`:
  built by `make release-local`.

Make targets:

| Target          | What it does                                             |
| --------------- | -------------------------------------------------------- |
| `make build`    | `go build -ldflags "-X main.version=$(VERSION)" -o bin/wirefan ./cmd/wirefan`; `VERSION` defaults to `git describe --tags --always --dirty` |
| `make test`     | `go test ./...`                                          |
| `make test-race`| `go test -race ./...`                                    |
| `make lint`     | `golangci-lint run`                                      |
| `make clean`    | `rm -rf bin/`                                            |
| `make loadtest` | builds `bin/loadtest`                                    |
| `make bench-image` | `docker build -f deploy/Dockerfile --build-arg VERSION=$(VERSION) -t wirefan:bench .` |
| `make bench`    | builds `bin/loadtest` and the `wirefan:bench` image, then runs `scripts/bench.sh` (needs Docker and bash) |
| `make release-local` | in a `golang:1.26.12-bookworm` container, builds `dist/wirefan_$(VERSION)_linux_amd64` and `_linux_arm64` (cgo, arm64 cross-compiled) plus `dist/SHA256SUMS`; pass `VERSION=vX.Y.Z` for release names |
| `make docs-sync`| prints reminders to keep ARCHITECTURE / DESIGN / PROTOCOL aligned |

Published release binaries come from `.github/workflows/release.yml`
instead: on a `v*` tag it runs the CI workflow, builds each arch natively,
smoke-tests `--version`, and attaches the binaries and `SHA256SUMS` to a
GitHub release.

---

## Living docs note

ARCHITECTURE.md is **navigation**, not specification. Keep it in sync:

- **Added or removed a package under `internal/`?** Update the repo map.
- **Changed the request lifecycle** (new pump, new dispatch path,
  reordered shutdown)? Update the lifecycle section and re-check the
  file:symbol landmarks.
- **Renamed or moved a function?** The file:symbol landmarks in this
  doc rot more slowly than line numbers, but they still rot;
  `make docs-sync` is a manual reminder, not an enforcement.
- **Added a new "common task"?** Add a row to "Where to look when".
- **Touching anything `docs/COMPATIBILITY.md` covers** (frames, error or
  close codes, HTTP API, flags, environment variables, metric names, the
  key database)? Within 1.x it may only be added to, never removed,
  renamed or changed in meaning. Packages under `internal/` are not
  covered.

The wire format and architectural rationale live elsewhere
(PROTOCOL.md / DESIGN.md). Don't duplicate them here.

---

## Further reading

- [`docs/DESIGN.md`](./docs/DESIGN.md): architectural decisions, alternatives considered, the *why*
- [`docs/PROTOCOL.md`](./docs/PROTOCOL.md): wire format, frame schemas, error and close codes
- [`docs/COMPATIBILITY.md`](./docs/COMPATIBILITY.md): what SemVer covers in 1.x
- [`docs/DEPLOY.md`](./docs/DEPLOY.md): production runbook for an Ubuntu 24.04 VPS
- [`docs/BENCHMARKS.md`](./docs/BENCHMARKS.md): performance numbers + methodology
- [`clients/js/README.md`](./clients/js/README.md): `@wirefan/client` usage
- `cmd/wirefan/main.go`: the canonical wiring example for every
  swappable interface in `internal/`
