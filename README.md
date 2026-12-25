<p align="center">
  <img src="docs/img/hero.png" alt="wirefan: one publish wire entering a hub and fanning out to many subscriber terminals" width="100%">
</p>

<p align="center">
  <a href="https://github.com/EthanY33/wirefan/releases/latest"><img alt="Latest release" src="https://img.shields.io/github/v/release/EthanY33/wirefan?style=flat-square&label=release&labelColor=1a1410&color=F0561C"></a>
  <a href="https://github.com/EthanY33/wirefan/actions/workflows/ci.yml"><img alt="CI" src="https://img.shields.io/github/actions/workflow/status/EthanY33/wirefan/ci.yml?branch=main&style=flat-square&label=ci&labelColor=1a1410"></a>
  <a href="go.mod"><img alt="Go version" src="https://img.shields.io/github/go-mod/go-version/EthanY33/wirefan?style=flat-square&label=go&labelColor=1a1410&color=4C8DF0"></a>
  <a href="LICENSE"><img alt="MIT license" src="https://img.shields.io/github/license/EthanY33/wirefan?style=flat-square&labelColor=1a1410&color=A8978B"></a>
</p>

<p align="center">
  <a href="https://wirefan.ethanyucetepe.dev/"><strong>Live demo</strong></a> &nbsp;&middot;&nbsp;
  <a href="#install">Install</a> &nbsp;&middot;&nbsp;
  <a href="#quickstart">Quickstart</a> &nbsp;&middot;&nbsp;
  <a href="#how-it-works">How it works</a> &nbsp;&middot;&nbsp;
  <a href="#client-library">Client</a> &nbsp;&middot;&nbsp;
  <a href="#performance">Performance</a> &nbsp;&middot;&nbsp;
  <a href="#running-it-in-production">Deploy</a> &nbsp;&middot;&nbsp;
  <a href="docs/PROTOCOL.md">Protocol</a>
</p>

wirefan is a WebSocket fanout server in a single Go binary. Clients
subscribe to named channels; anything published to a channel reaches every
subscriber on it. Channels named `private-*` or `presence-*` need a
short-lived, single-use token that your own app server asks wirefan to sign,
so your login logic decides who joins them and the key secret never reaches
a browser.

It is a small, auditable alternative to running Centrifugo or soketi when
what you need is channel fanout with token auth, not clustering, an admin
UI, or several transports.

**Who it is for:** developers running a small app on one VPS who need live
updates (chat, dashboards, notifications, multiplayer state) and would rather
not run Redis or pay for a hosted pub/sub service.

| | |
|---|---|
| **Protocol** | JSON over WebSocket, one object per frame, versioned `v1` ([spec](docs/PROTOCOL.md)) |
| **Auth** | API key per app; HMAC-SHA256 subscribe tokens bound to one connection and one channel, five-minute expiry, replay-protected |
| **Delivery** | FIFO per subscriber; a subscriber that cannot keep up never stalls the channel. By default it is disconnected, and with a drop policy it misses messages instead |
| **Operations** | Prometheus metrics and pprof on a loopback admin listener, graceful drain, checksum-verified upgrades that roll back on a failed health check |
| **Footprint** | One binary for linux/amd64 and linux/arm64; API keys in an embedded SQLite file |
| **Stability** | [SemVer from 1.0](docs/COMPATIBILITY.md): protocol, HTTP API, flags and metric names are stable across 1.x |

<p align="center">
  <img src="docs/demo.gif" alt="Two browser tabs of the wirefan live demo side by side: a pulse sent from either tab travels into the hub and fans out to both, each tab naming the other" width="100%">
</p>

<p align="center">
  Try it live at <a href="https://wirefan.ethanyucetepe.dev/">wirefan.ethanyucetepe.dev</a>
  (open it in two tabs).
</p>

## Install

Linux binaries for amd64 and arm64 are attached to every
[release](https://github.com/EthanY33/wirefan/releases) from v1.0.0 on,
next to a `SHA256SUMS` file (the v0.1.0 and v0.2.0 releases carry no
binaries). The release notes list the minimum glibc each binary
needs.

```bash
VER=v1.0.0
ARCH=amd64            # or arm64; check with uname -m (aarch64 is arm64)
curl -fLO https://github.com/EthanY33/wirefan/releases/download/${VER}/wirefan_${VER}_linux_${ARCH}
curl -fLO https://github.com/EthanY33/wirefan/releases/download/${VER}/SHA256SUMS
sha256sum -c --ignore-missing SHA256SUMS
chmod +x wirefan_${VER}_linux_${ARCH}
./wirefan_${VER}_linux_${ARCH} --version
```

Building from source needs Go 1.26 and a C compiler: the SQLite driver
uses cgo, and a binary built without it cannot open its key store.

```bash
git clone https://github.com/EthanY33/wirefan && cd wirefan
make build            # or: go build -o bin/wirefan ./cmd/wirefan
```

## Quickstart

```bash
./bin/wirefan --dev --allowed-origins='*'
```

`--allowed-origins` is required; `*` and any other pattern that matches every origin (such as `https://*` or `http://*`; scheme-only wildcards are refused too) are only accepted together with `--dev`.
The admin token is never printed. On first boot wirefan writes it to
`var/admin.token` (set `WIREFAN_STATE_DIR` to move it, or pass the token in
`WIREFAN_ADMIN_TOKEN`). `wirefan keys` reads it there and mints an API key on
the loopback admin listener. In a second shell in the same directory:

```bash
./bin/wirefan keys create --name dev
# id      01...
# secret  ...
```

`wirefan keys list` and `wirefan keys revoke <id>` go with it. Releases up to
v1.0.2 do not have these commands; for those,
[step 6 of the runbook](docs/DEPLOY.md#6-verify-and-mint-the-first-api-key)
shows the request to send with `curl`.

Open `http://localhost:8080/?key=<id>` in two tabs to watch a message fan
out, or point any WebSocket client at `ws://localhost:8080/v1/connect?key=<id>`:

```text
client  GET /v1/connect?key=<id>                                   (upgrade)
server  {"type":"connected","socket_id":"01...","version":"v1"}
client  {"type":"subscribe","channel":"chat"}
server  {"type":"subscribed","channel":"chat"}
client  {"type":"publish","channel":"chat","data":{"hello":"world"}}
server  {"type":"event","channel":"chat","data":{"hello":"world"},"id":"01..."}
```

Your backend can publish without a WebSocket. It needs the secret as well as
the id, and a release newer than v1.0.2:

```bash
curl http://localhost:8080/v1/publish \
  -H 'Authorization: Bearer <id>:<secret>' \
  -d '{"channel":"chat","data":{"hello":"world"}}'
# {"id":"01..."}
```

Keep the secret on your server. Clients only need the id, and a token for each
`private-` or `presence-` channel, which your server asks wirefan to sign.
Whoever has the id can publish as well, unless you
[make a key that can only listen](docs/DEPLOY.md#a-key-that-can-only-listen).

## How it works

<p align="center">
  <img src="docs/img/architecture.png" alt="Architecture: browsers connect to the public listener on port 8080, which runs the upgrade checks, per-connection pumps, fanout and the channel registry; the admin listener on loopback serves key administration, the key store, metrics and profiling" width="100%">
</p>

One process runs two listeners. The public one (`--listen`, default `:8080`)
carries WebSocket traffic, publishes over HTTP, token signing, the health
check and the demo page. The admin one (`--admin-addr`, default
`127.0.0.1:6060`) carries key administration, `/metrics` and
`/debug/pprof/*`, and stays on loopback unless you move it.

The interesting parts are swappable behind interfaces and chosen at boot,
so the same binary benchmarks both strategies:

- `--fanout=per-conn|sharded`: deliver inline on the publisher's goroutine,
  or hand off to a worker pool sized to `GOMAXPROCS`.
- `--registry=sync-map|sharded`: a `sync.Map` of channels, or 16
  `RWMutex`-guarded shards.
- `--store=sqlite|memory`: keys in SQLite with versioned, transactional
  migrations, or in memory for tests.

<p align="center">
  <img src="docs/img/message-lifecycle.png" alt="Sequence diagram: client A connects and subscribes, client B subscribes, client A publishes, and wirefan delivers the event to both subscribers" width="100%">
</p>

A publish is rate-limited per API key and, on a WebSocket, per connection. It
is stamped with a ULID and copied into the send buffer of every subscriber on
the channel.
Each connection has its own write pump and send buffer (320 messages by
default, and no more than 1 MiB once it holds 64), so one slow reader cannot
delay the others: when its buffer fills it is disconnected (with close code
1008 when its socket still accepts one) and everyone else keeps receiving.
The buffer holds more messages than the largest burst one key's rate limits
admit, so a burst within the byte limit cannot by itself fill it for a reader
that is keeping up. With `--slow-consumer-policy` a slow reader can stay
connected and miss messages instead.

<p align="center">
  <img src="docs/img/private-channel-auth.png" alt="Sequence diagram: the browser connects and learns its socket_id, asks your app server for access, your app server calls /v1/auth/sign with the key secret, wirefan returns a token, and the browser subscribes with it" width="100%">
</p>

For `private-` and `presence-` channels your app server is the gatekeeper. The browser asks it
for access; if your own login check passes, the app server calls
`POST /v1/auth/sign` with the key secret, and the browser subscribes with the
token it gets back. The token is bound to that connection's `socket_id` and
that channel, expires after five minutes, and works once. A reconnect gets a
new `socket_id` and a restart gets a new signing secret, so stale tokens stop
working on their own.

The full request lifecycle, repo map and "where to look when" guide are in
[`ARCHITECTURE.md`](ARCHITECTURE.md); the reasoning behind each choice is
in [`docs/DESIGN.md`](docs/DESIGN.md).

## Client library

[`clients/js`](clients/js) is `@wirefan/client`, a zero-dependency
TypeScript client for browsers and Node 22+. It reconnects with exponential
backoff and jitter, resubscribes every channel after a reconnect (asking your
`authorize` callback for fresh tokens, since tokens are single-use and bound
to a connection), and turns server error codes into typed errors. The demo
page above runs on it.

```js
import { WirefanClient } from "@wirefan/client";

const client = new WirefanClient({
  url: "wss://relay.example.com",
  key: "01...",
  authorize: async ({ socketId, channel }) => {
    const res = await fetch("/wirefan/token", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ socketId, channel }),
    });
    if (res.status === 403) return ""; // wirefan refuses it, so the client drops the channel
    if (!res.ok) throw new Error(`no token: HTTP ${res.status}`);
    return (await res.json()).token;
  },
});

await client.connect();
await client.subscribe("private-room", (ev) => console.log(ev.data));
client.publish("private-room", { hello: "world" });
```

`/wirefan/token` is a route on your own app server, which decides who may
join a channel. One to copy is
[`clients/js/examples/token-route.mjs`](clients/js/examples/token-route.mjs):
you give it your access check, and it gets the token from wirefan. In the
callback, return an empty string only when the user may not join, since it
makes the client drop the channel; throw on any other failure, which counts as
temporary, so that `subscribe()` rejects with your error and a resubscribe
after a reconnect is retried.

The client is not on npm yet; see
[`clients/js/README.md`](clients/js/README.md) to install it from the repo.
Any WebSocket client works too: the protocol is plain JSON.

## Performance

<p align="center">
  <img src="docs/img/bench-broadcast.png" alt="Bar chart: mean time a publish spends in the broadcast call, per fanout and registry combination at 100, 1,000 and 5,000 connections; sharded fanout is roughly half of per-conn fanout at every scale" width="100%">
</p>

Every number here traces to a raw output file under [`results/`](results),
produced by `scripts/bench.sh` driving `cmd/loadtest` against the server in
a Docker container limited to one CPU (`--cpus=1 --memory=6g`, amd64,
Windows/WSL2 host, load generator on the host over loopback). The runs
were recorded on 2026-08-06 against the 0.2 server; the 1.0 changes leave
the broadcast path alone apart from frame encoding. Each row is the
median-throughput run of three (ties go to the highest-numbered run), and
every run reconciles the load
generator's sent count against the server's own
`wirefan_messages_published_total`. Publishers are spread across a pool of
API keys so the per-key rate limit is never what gets measured.

Default configuration (`--fanout=per-conn --registry=sync-map`), ten
subscribers per channel, half the connections publishing:

| Connections | Channels | Rate per publisher | Delivered msg/s | Client p50 | Client p99 | Broadcast mean | Raw |
|---:|---:|---:|---:|---:|---:|---:|:---:|
| 500 | 50 | 10 msg/s | **23,568** | 1.06 ms | 6.68 ms | 20.5 us | [run](results/per-conn-sync-map-c500-rep3.txt) |
| 1,000 | 100 | 3 msg/s | 14,086 | 1.06 ms | 2.57 ms | 23.1 us | [run](results/per-conn-sync-map-c1000-rep3.txt) |
| 5,000 | 500 | 0.5 msg/s | 9,289 | 0.56 ms | 23.4 ms | 25.4 us | [run](results/per-conn-sync-map-c5000-rep2.txt) |

The rows use different publish rates (chosen so each scale's offered load
stays within what one CPU sustains cleanly), and the 5,000-connection row
used a 20 s ramp-up instead of 5 s, so delivered throughput is not
comparable down the column. 23,568 delivered messages per second is the
highest clean sustained rate measured on one vCPU with this harness. The
full Fanout x Registry matrix at 100, 1,000 and 5,000 connections, CPU and
heap profiles, and the exact commands are in
[`docs/BENCHMARKS.md`](docs/BENCHMARKS.md). To reproduce the 500-connection
row:

```bash
go build -o bin/loadtest ./cmd/loadtest
docker build -f deploy/Dockerfile --build-arg VERSION="$(git describe --tags --always --dirty)" -t wirefan:bench .
CONNS=500 CHANNELS=50 RATE=10 REPS=3 DURATION=30s CELLS="per-conn/sync-map" RUN_TAG=-repro bash scripts/bench.sh
```

`RUN_TAG` keeps your output next to the published files instead of
overwriting them.

Proven by the test suite rather than by a benchmark, and run under the race
detector in CI:

- **No goroutine leaks.** After 1,000 connections churn, the server returns
  to within a small tolerance of its goroutine baseline under both fanout
  strategies, and again after
  key revocation and shutdown close every connection
  ([`internal/server/leak_test.go`](internal/server/leak_test.go)).
- **FIFO per subscriber.** Each connection's buffered send channel keeps
  its order. Under the default per-conn fanout, Broadcast snapshots the
  subscriber set and releases the lock before sending, so publishes to one
  channel are not serialized, and total order across subscribers is
  deliberately not promised.
- **Graceful drain.** Shutdown refuses new connections, closes every open
  one with 1001, waits up to 30 seconds for them to deregister and then
  force-closes the rest ([`internal/server/shutdown_test.go`](internal/server/shutdown_test.go)),
  and `/v1/health` answers 503 while draining
  ([`internal/server/health_test.go`](internal/server/health_test.go)).
- **Idle connections stay up.** A client that only answers pings is never
  dropped, including past the 60 second cutoff older versions had; one that
  stops answering is disconnected within about 40 seconds
  ([`internal/conn/pumps_test.go`](internal/conn/pumps_test.go)).
- **Revocation is immediate.** Revoking an API key closes that key's open
  connections with 1008, including one whose upgrade was in flight when the
  revoke landed
  ([`internal/hub/hub_test.go`](internal/hub/hub_test.go)).

## Running it in production

<p align="center">
  <img src="docs/img/deploy-flow.png" alt="deploy.sh flow: verify checksum, stage, swap keeping the previous binary, start, health check; on success keep the previous binary for manual rollback, on failure roll back automatically; a checksum mismatch refuses before anything changes" width="100%">
</p>

[`docs/DEPLOY.md`](docs/DEPLOY.md) takes a fresh Ubuntu 24.04 VPS from any
provider to a public `wss://` endpoint: DNS, firewall, a checksum-verified
release binary, one-command provisioning (`deploy/provision.sh` sets up the
service user, systemd unit and Caddy for TLS), the first API key, backups
and metrics. Upgrades go through `deploy/deploy.sh`, which verifies the new
binary against `SHA256SUMS`, keeps the previous binary and database, and puts
them back if the health check fails. Appendices cover Docker, a Cloudflare
Tunnel for machines without a public IP, and running behind Cloudflare's
proxy. The [live demo](https://wirefan.ethanyucetepe.dev/)
runs this setup on a Google Cloud e2-micro (2 shared vCPUs, 1 GB RAM), plus
the egress controls in [Appendix D](docs/DEPLOY.md#appendix-d-a-public-demo).

<details>
<summary><b>How a release is built</b></summary>
<br>
<p align="center">
  <img src="docs/img/ci-release-pipeline.png" alt="Pipeline: every push to main and every pull request runs the jobs build, vuln, client-js, check-script and systemd-unit, which all have to pass before a merge; a version tag runs CI, builds amd64 and arm64 natively with the version stamped in, publishes SHA256SUMS and CHANGELOG notes to a GitHub release, which deploy.sh installs" width="100%">
</p>
</details>

## Why these choices

- **`coder/websocket`.** A context-aware API with a small surface, and
  actively maintained (it is the continuation of `nhooyr/websocket`).
- **SQLite, not a database server.** API keys are a small, rarely written
  table. One file, zero operations, and `wirefan db backup` copies it while
  the server runs.
- **No per-channel broadcast lock.** Broadcast snapshots subscribers and
  releases the lock before sending, so concurrent publishes to one channel
  are not serialized behind each other's send loops. (A slow subscriber
  never blocks a send either way. By default a full buffer disconnects it,
  and with a drop policy it misses messages instead.) The cost is that there
  is no total order across subscribers, only per subscriber.
- **A signing secret that never leaves the process.** It is generated at
  boot and held in memory, so there is no key material on disk to steal and
  a restart invalidates every outstanding token. Tokens are bound to one
  `socket_id`, so a leaked token cannot be replayed on another connection.
- **Swappable fanout and registry.** Two implementations of each, selected
  by flag, so the benchmark compares real binaries rather than hand-edited
  builds.

## Out of scope for 1.x

- Multiple wirefan processes sharing fanout (for example through Redis).
  1.x is one process by design.
- Message history and replay.
- Presence membership lists and join/leave events. The `presence-` prefix
  is reserved and token-protected today.
- Publishing `@wirefan/client` to npm.

What ships next and what is not scheduled is in [`ROADMAP.md`](ROADMAP.md).

## Development

```bash
make build        # bin/wirefan, version stamped from git describe
make test-race    # full suite under the race detector
make lint         # golangci-lint
make bench        # benchmark matrix; needs Docker and bash; overwrites results/ unless RUN_TAG is set
cd clients/js && npm ci && npm test
```

See [`CONTRIBUTING.md`](CONTRIBUTING.md) for setup (cgo on Windows
included) and the invariants reviews check. Report security problems
privately as described in [`SECURITY.md`](SECURITY.md).

## Docs

| | |
|---|---|
| [`ARCHITECTURE.md`](ARCHITECTURE.md) | Repo map, request lifecycle, where to look when |
| [`docs/PROTOCOL.md`](docs/PROTOCOL.md) | Wire format, error and close codes, token format, limits |
| [`docs/DESIGN.md`](docs/DESIGN.md) | Architectural decisions and the alternatives considered |
| [`docs/DEPLOY.md`](docs/DEPLOY.md) | Production runbook for an Ubuntu 24.04 VPS |
| [`docs/BENCHMARKS.md`](docs/BENCHMARKS.md) | Methodology, full results and profiles |
| [`docs/COMPATIBILITY.md`](docs/COMPATIBILITY.md) | What SemVer covers from 1.0 on |
| [`clients/js/README.md`](clients/js/README.md) | `@wirefan/client` usage and reconnect semantics |
| [`CHANGELOG.md`](CHANGELOG.md) | Release notes |
| [`ROADMAP.md`](ROADMAP.md) | What ships next and what is not scheduled, with a plan doc for each area |

The diagrams were designed in Figma and each one cites the source files it
was drawn from.

## License

MIT. See [`LICENSE`](LICENSE).
