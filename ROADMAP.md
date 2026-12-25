# Roadmap

This file covers the work considered for wirefan after v1.0.1: what ships in
v1.1, what is not scheduled, and what stays out on purpose. Nothing is
scheduled after v1.1 at the moment. Every item is grounded in a specific
file, function or doc passage in this repository and has a GitHub issue with
the original problem statement. The issues of items that are not scheduled
are closed, and the plan documents keep their full design.

Estimates are hours for one developer using an AI coding assistant,
including tests and doc updates. Wall-clock time for long benchmark and
soak runs is not counted.

## How the roadmap is organized

* **Milestones** are releases. v1.1 is the next one. Until it is tagged, its
  changes are under "Unreleased" in [`CHANGELOG.md`](CHANGELOG.md). A 1.x
  minor release contains only additive changes, as
  [`docs/COMPATIBILITY.md`](docs/COMPATIBILITY.md) requires: new flags,
  env vars, endpoints, optional frame fields, frame types, error codes,
  metrics and label values, never a removal, rename or change of meaning.
  v2.0 collects changes that break that promise. It has no items yet.
* **Not scheduled** means that an item belongs to no release. An earlier
  version of this file spread the work over v1.1, v1.2 and v1.3. What was
  built ships together in v1.1, and the rest is listed here with the reason.
* **Epics** group related items. Each epic has a plan document under
  [`docs/roadmap/`](docs/roadmap/) with the current state, what shipped and
  where it differs from the plan, the design of what is not scheduled,
  protocol or API changes, compatibility impact, the task breakdown, a test
  plan and known gaps.
* **Labels** on the issues follow `area:*` (which part of the tree),
  `kind:*` (what sort of work) and `epic:<slug>`.

### Items listed as out of scope for 1.x

README ("Out of scope for 1.x") lists presence member lists, message history
and replay, multi-process fanout and publishing `@wirefan/client` to npm.
CONTRIBUTING and `docs/COMPATIBILITY.md` ("Scope of 1.x") list the first
three as well. All four stay out of 1.x:

* **npm publish.** An earlier version of this file planned it for v1.2. It is
  not scheduled for 1.x, because it needs an npm organization that does not
  exist, and a published version is hard to take back. It would change no
  server contract, since the JS client is versioned separately (0.x) and is
  not covered by the server's 1.x promise. The steps are kept in
  [05-client-sdks.md](docs/roadmap/05-client-sdks.md#npm-publish).
* **Presence lists, history and multi-process fanout.** `docs/DESIGN.md`
  section 14 states that each one changes the design rather than adding to
  it. They are listed under [Not planned](#not-planned).

## Milestones

### v1.1: the next release (26 issues, 143 h)

Gives operators flags for the limits and for slow clients, a readiness
check, audit lines, more metrics and commands for keys and backups. Adds key
scopes, secret rotation, a limit for each client address inside a shared key,
publishing over HTTP and confirmed publishes. The JavaScript client stops
when the server refuses its key and comes back sooner after a lost network.
The load generator no longer loses samples, the memory of an idle connection
is measured, and CI fuzzes the parsers, tests three platforms and opens the
demo page in a browser.

| What shipped | Issue | Epic | Est. |
| ------------ | ----- | ---- | ---- |
| Per-IP sub-limit inside a key, off unless `WIREFAN_KEY_IP_RATE` is set | [#45](https://github.com/EthanY33/wirefan/issues/45) | abuse-resistance | 6 h |
| Tighter systemd sandbox, with a CI job that runs the unit under load | [#47](https://github.com/EthanY33/wirefan/issues/47) | abuse-resistance | 3 h |
| Binary frames are refused, as `docs/PROTOCOL.md` 2 requires | [#48](https://github.com/EthanY33/wirefan/issues/48) | protocol-api | 2 h |
| Flags for the rates, channels per connection, subscribers per channel and message size | [#49](https://github.com/EthanY33/wirefan/issues/49) | operability | 7 h |
| `--slow-consumer-policy`, with a count of what the drop policies drop | [#50](https://github.com/EthanY33/wirefan/issues/50) | operability | 5 h |
| Metrics for rate-limited requests and for why connections end, without a dashboard | [#51](https://github.com/EthanY33/wirefan/issues/51) | operability | 7 h |
| Load generator that counts every latency sample and times late publishes from when they were due | [#53](https://github.com/EthanY33/wirefan/issues/53) | performance | 5 h |
| Fuzz target for client messages | [#54](https://github.com/EthanY33/wirefan/issues/54) | testing | 4 h |
| Fuzz target and property tests for subscribe tokens | [#55](https://github.com/EthanY33/wirefan/issues/55) | testing | 3 h |
| Tests that run the load generator against a real server, and shellcheck | [#59](https://github.com/EthanY33/wirefan/issues/59) | testing | 3 h |
| Key scopes: keys that only listen, or use only some channels | [#61](https://github.com/EthanY33/wirefan/issues/61) | key-management | 10 h |
| A new secret for a key without a new id, with an overlap | [#64](https://github.com/EthanY33/wirefan/issues/64) | key-management | 6 h |
| `POST /v1/publish` | [#66](https://github.com/EthanY33/wirefan/issues/66) | protocol-api | 8 h |
| Optional publish ack with the event id, and `publishWithAck()` in the client | [#67](https://github.com/EthanY33/wirefan/issues/67) | protocol-api | 6 h |
| `GET /v1/ready`, which reads the key store | [#68](https://github.com/EthanY33/wirefan/issues/68) | operability | 4 h |
| Audit lines for admin actions, `--log-format` and `--log-level` | [#69](https://github.com/EthanY33/wirefan/issues/69) | operability | 5 h |
| Browser test of the demo page, on every pull request | [#70](https://github.com/EthanY33/wirefan/issues/70) | testing | 8 h |
| JavaScript client that stops when its key is revoked or refused, and type-checked tests | [#71](https://github.com/EthanY33/wirefan/issues/71) | client-sdks | 6 h |
| `wirefan keys create`, `list` and `revoke` | [#75](https://github.com/EthanY33/wirefan/issues/75) | cli-examples | 6 h |
| CI on Linux arm64 and Windows, without macOS | [#76](https://github.com/EthanY33/wirefan/issues/76) | testing | 6 h |
| A warning for bad entries in `WIREFAN_TRUSTED_PROXIES`, without the planned flags, config file and check | [#77](https://github.com/EthanY33/wirefan/issues/77) | operability | 6 h |
| `wirefan db backup` and `wirefan db check` | [#78](https://github.com/EthanY33/wirefan/issues/78) | operability | 7 h |
| JavaScript client that reconnects soon after the network or the tab comes back | [#81](https://github.com/EthanY33/wirefan/issues/81) | client-sdks | 4 h |
| Token route for private channels, to copy into an app server | [#83](https://github.com/EthanY33/wirefan/issues/83) | client-sdks | 5 h |
| `wirefan tail` and `wirefan publish` | [#86](https://github.com/EthanY33/wirefan/issues/86) | cli-examples | 5 h |
| Memory and goroutines of an idle connection, [measured](docs/BENCHMARKS.md#idle-connections) | [#90](https://github.com/EthanY33/wirefan/issues/90) | performance | 6 h |

### Not scheduled (26 issues, 167 h)

None of these is a known bug. Each item waits until somebody needs it, and
its section in the plan document has the full reason, the design and what to
know before building it.

| Item | Issue | Est. | Why not now |
| ---- | ----- | ---- | ----------- |
| [Sign socket binding](docs/roadmap/01-abuse-resistance.md#sign-socket-binding) | [#43](https://github.com/EthanY33/wirefan/issues/43) | 4 h | Would not stop a leaked secret from being used |
| [Sign endpoint throttling](docs/roadmap/01-abuse-resistance.md#sign-endpoint-throttling) | [#44](https://github.com/EthanY33/wirefan/issues/44) | 5 h | A secret is 32 random bytes, so guessing one is not practical |
| [Demo host hardening](docs/roadmap/01-abuse-resistance.md#demo-host-hardening) | [#46](https://github.com/EthanY33/wirefan/issues/46) | 6 h | Covers a single server, and no abuse has been seen that calls for it |
| [Microbenchmarks](docs/roadmap/07-performance.md#measurement-first) | [#52](https://github.com/EthanY33/wirefan/issues/52) | 6 h | No slowdown reported, and the time goes into socket writes |
| [Shutdown race tests](docs/roadmap/08-testing.md#shutdown-race-tests) | [#56](https://github.com/EthanY33/wirefan/issues/56) | 4 h | The risky parts have direct tests |
| [Lint config](docs/roadmap/08-testing.md#lint-config) | [#57](https://github.com/EthanY33/wirefan/issues/57) | 4 h | Names no bug |
| [Coverage and flake detection](docs/roadmap/08-testing.md#coverage-and-flake-detection) | [#58](https://github.com/EthanY33/wirefan/issues/58) | 5 h | The flaky tests that turned up were fixed directly |
| [Per-key rate overrides](docs/roadmap/03-key-management.md#per-key-rate-overrides) | [#60](https://github.com/EthanY33/wirefan/issues/60) | 8 h | Every key already has a budget of its own, and flags set the size for all of them |
| [Expiry](docs/roadmap/03-key-management.md#expiry) | [#62](https://github.com/EthanY33/wirefan/issues/62) | 6 h | A scheduled `wirefan keys revoke` does the same |
| [Stats and kick](docs/roadmap/03-key-management.md#stats-and-kick) | [#63](https://github.com/EthanY33/wirefan/issues/63) | 6 h | A kicked client is back within a second |
| [OpenAPI spec](docs/roadmap/02-protocol-api.md#openapi-spec) | [#65](https://github.com/EthanY33/wirefan/issues/65) | 5 h | A second copy of tables that `docs/PROTOCOL.md` already has |
| [Typed payloads](docs/roadmap/05-client-sdks.md#typed-payloads) | [#72](https://github.com/EthanY33/wirefan/issues/72) | 5 h | A type would label the data without checking it |
| [Smaller client builds](docs/roadmap/05-client-sdks.md#bundle) | [#73](https://github.com/EthanY33/wirefan/issues/73) | 4 h | Nobody has reported a problem with the size |
| [npm publish](docs/roadmap/05-client-sdks.md#npm-publish) | [#74](https://github.com/EthanY33/wirefan/issues/74) | 6 h | Needs an npm organization, and is hard to take back |
| [Container image and signatures](docs/roadmap/04-operability.md#container-image-and-signatures) | [#79](https://github.com/EthanY33/wirefan/issues/79) | 8 h | The release binary is the supported install |
| [Tracing RFC](docs/roadmap/04-operability.md#tracing-rfc) | [#80](https://github.com/EthanY33/wirefan/issues/80) | 5 h | No production traffic and no collector to design for |
| [Publish outbox](docs/roadmap/05-client-sdks.md#publish-outbox) | [#82](https://github.com/EthanY33/wirefan/issues/82) | 5 h | An app can build one on the typed error and `resubscribed` |
| [React hooks](docs/roadmap/05-client-sdks.md#react-hooks) | [#84](https://github.com/EthanY33/wirefan/issues/84) | 8 h | A second package on top of a client that is not on npm |
| [Go client](docs/roadmap/05-client-sdks.md#go-client) | [#85](https://github.com/EthanY33/wirefan/issues/85) | 14 h | Nothing waits for it |
| [Examples](docs/roadmap/06-cli-examples.md#examples) | [#87](https://github.com/EthanY33/wirefan/issues/87) | 12 h | Three apps to maintain, and the token route closed the real gap |
| [Queue depth metric](docs/roadmap/07-performance.md#queue-depth-metric) | [#88](https://github.com/EthanY33/wirefan/issues/88) | 3 h | The broadcast latency already contains the wait |
| [Hot channel and large fan-out](docs/roadmap/07-performance.md#hot-channel-and-large-fan-out) | [#89](https://github.com/EthanY33/wirefan/issues/89) | 6 h | One channel always uses one worker, so the main question is answered |
| [Allocation removal](docs/roadmap/07-performance.md#allocation-removal) | [#91](https://github.com/EthanY33/wirefan/issues/91) | 8 h | All allocation together is under 7 percent of the CPU profile |
| [Multi-core scaling](docs/roadmap/07-performance.md#multi-core-scaling) | [#92](https://github.com/EthanY33/wirefan/issues/92) | 8 h | Needs a second rented machine |
| [Compression spike](docs/roadmap/07-performance.md#compression-spike) | [#93](https://github.com/EthanY33/wirefan/issues/93) | 8 h | No bandwidth problem reported |
| [Soak](docs/roadmap/08-testing.md#soak) | [#94](https://github.com/EthanY33/wirefan/issues/94) | 8 h | No leak seen, and everything that grows is swept or bounded |

### v2.0: breaking changes (no items yet)

No item requires a breaking change. This milestone exists so
that a change which would break `docs/COMPATIBILITY.md` has a place to
go instead of landing in a minor. An item enters it only with an accepted
design document, as `docs/DESIGN.md` section 14 requires for anything on
its non-goals list.

One candidate is recorded in the plan documents: turn on the per-IP sub-limit
inside a key by default
([01-abuse-resistance.md](docs/roadmap/01-abuse-resistance.md)). Making
`--sign-same-key-only` the default is no longer one. `docs/DEPLOY.md` now
recommends signing with another key than the one the browser connects with,
and that default would refuse it.

**Total: 52 issues, 310 hours. v1.1 ships 26 of them (143 hours), and the
other 26 (167 hours) are not scheduled.**

## Epics

| Epic | Plan | Shipped in v1.1 | Not scheduled | Hours |
| ---- | ---- | --------------- | ------------- | ----- |
| `abuse-resistance` | [01-abuse-resistance.md](docs/roadmap/01-abuse-resistance.md) | 2 issues, 9 h | 3 issues, 15 h | 24 |
| `protocol-api` | [02-protocol-api.md](docs/roadmap/02-protocol-api.md) | 3 issues, 16 h | 1 issue, 5 h | 21 |
| `key-management` | [03-key-management.md](docs/roadmap/03-key-management.md) | 2 issues, 16 h | 3 issues, 20 h | 36 |
| `operability` | [04-operability.md](docs/roadmap/04-operability.md) | 7 issues, 41 h | 2 issues, 13 h | 54 |
| `client-sdks` | [05-client-sdks.md](docs/roadmap/05-client-sdks.md) | 3 issues, 15 h | 6 issues, 42 h | 57 |
| `cli-examples` | [06-cli-examples.md](docs/roadmap/06-cli-examples.md) | 2 issues, 11 h | 1 issue, 12 h | 23 |
| `performance` | [07-performance.md](docs/roadmap/07-performance.md) | 2 issues, 11 h | 6 issues, 39 h | 50 |
| `testing` | [08-testing.md](docs/roadmap/08-testing.md) | 5 issues, 24 h | 4 issues, 21 h | 45 |

**abuse-resistance.** Every connection on a key spends one shared publish
bucket, so one source IP on the public demo key could starve every other
visitor. v1.1 adds an optional limit for each client address inside a key
(`internal/conn/handler.go: allowKey`), and a tighter systemd sandbox that CI
runs. `/v1/auth/sign` still has no limiter and does not check that
`socket_id` belongs to the calling key (`internal/server/rest.go: sign`,
stated in `docs/DESIGN.md` section 5), and the demo host's SSH, fail2ban and
connection-limit setup lives nowhere in the repository.

**protocol-api.** Publishing required an open, subscribed WebSocket, a
successful publish was never acknowledged, and binary frames were processed
as JSON despite the text-only rule in `docs/PROTOCOL.md` 2. v1.1 has
`POST /v1/publish`, an opt-in `published` ack and the text-only check. An
OpenAPI spec held in sync with the router by a test is not scheduled.

**key-management.** A key had an id, a name, a secret hash and the times when
it was created and revoked, and nothing else. v1.1 adds scopes with
channel-prefix allowlists, and a new secret with an overlap window. Per-key
rate overrides, expiry, and admin stats and kick endpoints are not scheduled.
Each schema change is an appended migration in `internal/store/migrate.go`.

**operability.** v1.1 turns the limits and the slow-consumer policy into
flags, probes the store for readiness, writes an audit trail of admin
actions, counts refusals and closed connections in Prometheus, and backs up
and checks the key database. The release still ships only binaries and
unsigned checksums. A signed container image and a written RFC before tracing
returns are not scheduled.

**client-sdks.** The JS client retried forever on final answers such as a
revoked key and reconnected only on a timer. v1.1 fixes both and adds an
example of the app server's half of private-channel auth. The client still
throws on publish while reconnecting, has untyped payloads and is not on npm.
Those three, React hooks and an official Go client are not scheduled.

**cli-examples.** Key management in `docs/DEPLOY.md` was hand-written curl,
and there was no way to watch or publish to a channel from a shell. v1.1 has
`wirefan keys`, `wirefan tail` and `wirefan publish`. An `examples/`
directory with a CI smoke job is not scheduled, so the demo page stays the
only sample application.

**performance.** v1.1 fixes the load generator, which silently dropped
latency samples, and measures the memory of an idle connection. No
`testing.B` benchmark exists, and every published throughput number uses 10
subscribers per channel on one CPU. The benchmarks for hot channels and many
cores, and removing allocations on the publish path where a benchmark shows a
gain, are not scheduled.

**testing.** v1.1 adds fuzz targets, CI on Linux arm64 and Windows, a browser
test of the demo page and tests of the load generator. There is no coverage
measurement, no repeated-run flake detection and no long soak, and the
sharded fanout's shutdown ordering is documented in
`internal/server/server.go` without a test that checks it.

## Not planned

These items are excluded on purpose. Reopening one needs a design
document first, as `docs/DESIGN.md` section 14 requires.

| Item | Reason |
| ---- | ------ |
| Multi-process fanout (Redis or otherwise) | `docs/COMPATIBILITY.md` "Scope of 1.x" and `docs/DESIGN.md` 14: a design change, not an addition. Sticky versus stateless routing is an open question (`docs/DESIGN.md` 13). |
| Presence member lists and join/leave events | `docs/DESIGN.md` 13 says not to decide the presence model until there is a real first user; 14 says it does not land in 1.x. |
| Message history and replay, and session resume built on it | `docs/DESIGN.md` 12.3 and 14: changes the design rather than adding to it, and collides with the registry sweeper. |
| Per-key token signing secrets | `docs/DESIGN.md` 5.3 rejected option (a); a single server-held secret per boot is the settled 1.x design. |
| Persisting the token signing secret across restarts | Tokens are bound to `socket_id` and a restart drops every socket, so no pre-restart token could be reused. It would add a secret at rest for no gain. |
| Per-key channel namespacing for tenants | Server-wide channel names are documented behavior (`docs/PROTOCOL.md` 6) for a single-operator server, with no use case asking for isolation. Key scopes with channel-prefix allowlists (v1.1) cover the access-control part. |
| Channel occupied/vacated webhooks | A new outbound subsystem (delivery, retries, signing) with no doc passage or user need behind it. |
| WebTransport / HTTP/3, MessagePack or Protobuf wire formats, a custom epoll loop | `docs/DESIGN.md` 8.3, 8.4 and 14: deliberate non-goals. |
| Pusher-protocol compatibility | `docs/DESIGN.md` 13 and 14: would creep the spec. |
| Exactly-once or ordered delivery across reconnects | `docs/DESIGN.md` 14. The opt-in client outbox, which is not scheduled, would narrow loss during a reconnect but keep at-most-once semantics. |
