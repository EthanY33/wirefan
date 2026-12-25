# 07. Performance

Epic label: `epic:performance`. Estimate: 50 h, of which 11 h shipped in
v1.1 and 39 h are not scheduled.

## Goal

Make the published numbers trustworthy first, then measure the cases the
design is most likely to fail at, and change code only where a measurement
shows a gain:

1. Microbenchmarks for the publish hot path, tracked per PR. Not scheduled.
2. A load generator that does not drop latency samples or suffer from
   coordinated omission. Shipped in v1.1.
3. Results for memory per idle connection. Shipped in v1.1. Results for hot
   channels and large fan-out, and for 2 to 8 cores, are not scheduled.
4. Zero-allocation broadcast and frame encoding, if the benchmarks justify
   it. Not scheduled.
5. A decision, backed by numbers, on permessage-deflate. Not scheduled.

## Current state

* **No microbenchmarks.** There is no `func Benchmark` in any `_test.go`.
  The only harness is the Docker matrix in `scripts/bench.sh`, which needs
  Docker and takes many minutes. `docs/BENCHMARKS.md` ("Environment") says
  that the throughput and latency tables predate 1.0, and lists what has
  changed on the publish path since.
* **Load generator.** `cmd/loadtest` counts every latency sample and times a
  late publish from when it was due.
* **Uniform, small channels.** The load generator assigns channel
  `loadtest-(i % channels)`, and every published throughput result uses 10
  subscribers per channel. The per-channel cap is 10 000 by default
  (`docs/PROTOCOL.md` 9).
* **Hot channel behavior.** `internal/fanout/sharded.go: shardFor` hashes the
  channel name with `fnv.New32a` over `[]byte(name)`, so one hot channel maps
  to one worker. `ShardedPool.Broadcast` blocks on a 1024-slot shard queue
  while holding `mu.RLock`. No metric exposes queue depth.
* **Per-publish allocations.** `internal/hub/channel.go: Broadcast` builds a
  new `[]registry.Subscriber` per publish (16 bytes per subscriber, so about
  160 KB at the 10 000 cap). `internal/conn/handler.go: Publish`, the one
  encoder for WebSocket and HTTP publishes, builds a `map[string]any` that
  `marshalFrame` encodes.
* **One CPU.** Every published run uses a container with one CPU of quota
  (GOMAXPROCS 2) and a load generator on the same host. `bench.sh` accepts
  `CPUS` and records GOMAXPROCS, but no result exists above 1.
  `cmd/wirefan/main.go` sizes the sharded pool by `GOMAXPROCS`, and the
  default fanout is `per-conn`.
* **Memory per connection.** `conn.Run` starts two pump goroutines beside the
  one of the request, and a connection has a 320-slot send channel and two
  `rate.Limiter`s. What that costs is measured in
  [BENCHMARKS.md](../BENCHMARKS.md#idle-connections).
* **Compression.** `internal/server/upgrade.go` builds `AcceptOptions` with
  only `OriginPatterns`, and `docs/PROTOCOL.md` 2 says compression is not
  negotiated. `coder/websocket` v1.8.17 supports `CompressionMode`.

## Shipped in v1.1

### Load generator histogram

[#53](https://github.com/EthanY33/wirefan/issues/53). Latency samples went
through a channel that dropped them without a word when it was full, and a
publish that came due while the one before it blocked was skipped. Now every
sample is counted, and an overdue publish is sent late and timed from when it
was due, so a stall shows as latency. `SUMMARY` ends with `samples=`. The
published tables come from the old code, and `docs/BENCHMARKS.md`
("Methodology") says why they still hold. Built differently from the plan:

* One histogram of 57 KiB is shared by all connections
  (`cmd/loadtest/hist.go`), with buckets less than 0.8 percent wide. One per
  goroutine would take about 290 MB at 5 000 connections.
* A publish that is on time is stamped when it is sent. Only a late one uses
  the time it was due, so the delay of the generator's own timer stays out of
  the numbers.
* After a stall of several seconds the catch-up can exceed the server's rate
  limits and fail the run with exit status 5. That is intended, because the
  offered load was not held.
* `--json`, `lost=` and `p90` were left out. `bench.sh` still reads
  `SUMMARY`, and `lost=` could never be anything but 0.

### Idle memory

[#90](https://github.com/EthanY33/wirefan/issues/90). With `PUBLISHERS=0`,
`scripts/bench.sh` measures what an open connection costs that only
subscribes: resident memory, heap in use, stack in use and goroutines. The
result and the commands are in
[BENCHMARKS.md](../BENCHMARKS.md#idle-connections). Built differently from
the plan:

* It is a setting of the existing harness. There is no `--hold` mode and no
  `scripts/memcurve.sh`.
* The scales are 1 000, 5 000 and 10 000 connections. 2 000 and 20 000 were
  left out.
* Each raw file names the build of the server it measured, because the number
  goes stale when the buffers of a connection change.
* The CI guard was left out. CI runs the tests under the race detector, which
  inflates memory, so a guard would need a job of its own.
* There is no "this many fit in 1 GB". A proxy holds the same connections
  next to wirefan, and its memory comes on top.

## Not scheduled

The issues of these six items are closed. Their design is kept here in full,
together with what turned up after it was written.

### Measurement first

Not scheduled ([#52](https://github.com/EthanY33/wirefan/issues/52), 6 h),
because no slowdown on the publish path has been reported and the workflow
would only warn about one. The committed CPU profile (`docs/BENCHMARKS.md`,
"CPU and heap profile") shows the time going into socket writes, not into the
code that these benchmarks would watch.

Microbenchmarks, all with `b.ReportAllocs`:

| Benchmark | Package | Parameters |
| --------- | ------- | ---------- |
| `BenchmarkBroadcast` | `internal/hub` | 10, 100, 1 000, 10 000 subscribers |
| `BenchmarkMarshalFrame`, `BenchmarkHandlePublish` | `internal/conn` | fake ws, `PolicyDropNewest` |
| `BenchmarkConnSend` | `internal/conn` | per policy |
| `BenchmarkShardedPoolBroadcast`, `BenchmarkShardFor` | `internal/fanout` | |
| `BenchmarkRegistryGetOrCreate` | `internal/registry` | parallel, both registries |

`.github/workflows/bench.yml` runs on PRs touching `internal/**`: `go test
-run=^$ -bench=. -count=10` on base and head, `benchstat` comparison in the
job summary, a warning (not a failure) above a 10 percent regression because
shared runners are noisy. `docs/BENCHMARKS.md` gains a Microbenchmarks
section with a reference run, explaining how it relates to the Docker matrix.

What to know before building it:

* Write the benchmarks together with the allocation removal below, which
  cannot be judged without them.
* Until then a change to the publish path has nothing to be compared with
  except the Docker matrix, and that has not been rerun since before 1.0.

### Queue depth metric

Not scheduled ([#88](https://github.com/EthanY33/wirefan/issues/88), 3 h),
because the stall it would show is already measured.
`wirefan_broadcast_latency_seconds` times the whole `Broadcast` call, so with
`--fanout=sharded` a wait on a full queue is in it, in buckets up to 3.2 s.
The sharded fanout is opt-in, and nothing in `deploy/` turns it on.

`wirefan_fanout_queue_depth{shard}` (gauge read at scrape time) and
`wirefan_fanout_enqueue_wait_seconds` (histogram) on `ShardedPool`. Shard
count equals `GOMAXPROCS`, so the label is bounded. This lands before the
hot-channel runs so their results can explain where time goes.
`docs/DEPLOY.md` documents both.

What to know before building it:

* Record the wait only when a send really blocks, so that the fast path stays
  free of it.
* Decide whether to register the metrics only under `--fanout=sharded` or to
  report 0 under `per-conn`, and document the choice.
* `TestExpositionNamesAndHelp` in `internal/metrics` fails on a metric that
  it does not list, so both names have to go in there.
* What stays invisible until then is which shard is full.
* The issue also asked for a panel on the Grafana dashboard. No dashboard was
  built ([04-operability.md](04-operability.md)).

### Hot channel and large fan-out

Not scheduled ([#89](https://github.com/EthanY33/wirefan/issues/89), 6 h),
because its main question has an answer. Every publish on a channel goes to
the same worker (`shardFor`, and `docs/DESIGN.md` 3.1), so the sharded fanout
cannot spread one hot channel across cores. What is left is a benchmark with
no reported failure behind it. It needs a quiet machine.

Load generator flags `--subs-per-channel`, `--zipf` (Zipf-distributed channel
popularity) and a single-channel mode with one publisher and up to 10 000
subscribers. Runs at 100, 1 000, 5 000 and 10 000 subscribers on one channel
and with a Zipf skew, for both fanouts, reporting per-subscriber lag, drops
and slow-consumer disconnects. The raw files go under `results/`, and
`docs/BENCHMARKS.md` gains a section "Large fan-out and skew" that says
whether the sharded fanout helps on a hot channel. Findings that point at a
design change (for example splitting a large subscriber set across workers)
become follow-up issues with the data attached.

What to know before building it:

* `--channels=1` already puts every connection on one channel. The skew is
  what the load generator cannot do yet.
* `scripts/bench.sh` already runs both fanouts, but it fails a cell in which
  the server dropped a message. A run that is meant to report drops needs a
  way around that check.
* `--publishers` is a share within the group of each key. A run with exactly
  one publisher therefore needs a single key, and a ramp slow enough for the
  100 subscribes a second that a key may make by default.
* Until then nothing above 10 subscribers per channel is published, so large
  fan-out stays unmeasured.

### Multi-core scaling

Not scheduled ([#92](https://github.com/EthanY33/wirefan/issues/92), 8 h),
because no reported problem is behind it, and it needs a second rented
machine. The published numbers say that they come from one CPU with the load
generator on the same host.

The matrix at `CPUS=1,2,4,8`, three repetitions each, on a Linux host with
`--cpuset-cpus` (so GOMAXPROCS equals the core count) and the load generator
on a separate machine. `bench.sh` records host CPU model, core count and
kernel in each results header and refuses to run the load generator on the
same host unless `LOADGEN_LOCAL=1`. `docs/BENCHMARKS.md` gains a table and a
plot with delivered messages per second and server CPU per core count, and
its environment table names the load host. The fanout recommendation in
`docs/DESIGN.md` and README is confirmed or changed with the data cited.

What to know before building it:

* `CPUS` in `bench.sh` sets a CPU quota (`docker run --cpus`) and pins
  nothing. The runs need the cpuset option as well.
* Whether `--fanout=sharded` helps on many cores is design reasoning until
  then, not a measurement. The default stays `per-conn`.

### Allocation removal

Not scheduled ([#91](https://github.com/EthanY33/wirefan/issues/91), 8 h),
because the saving would be too small to notice. In the committed CPU profile
socket writes take about 46 percent and all memory allocation under 7
percent, and neither `hub.Broadcast` nor `marshalFrame` is in the top 40.

1. `registry.Channel` keeps a copy-on-write subscriber slice behind an
   `atomic.Pointer`, rebuilt on `Subscribe` and `Unsubscribe`, so
   `Broadcast` iterates a stable slice with no allocation and no lock. The
   `Deleted` / `ErrChannelDeleted` protocol with the sweeper is preserved.
2. The publish frame becomes a typed struct with fields in the order
   `channel`, `data`, `id`, `type` (the order `encoding/json` gives the
   current map), encoded into a pooled buffer, so output stays
   byte-identical.
3. `shardFor` computes FNV-1a inline over the string with no conversion.

Each change ships only if `benchstat` shows fewer allocs/op and the Docker
matrix shows no throughput loss, in the cell with 1 000 connections and
sharded fanout and registry among others.

What to know before building it:

* Rebuilding the copy-on-write slice on every subscribe makes filling a
  channel of 10 000 subscribers quadratic.
* The send queues keep the frame, so it has to be copied out of a pooled
  buffer.
* The frame has to keep what `marshalFrame` does: no HTML escaping.
* Whether `shardFor` allocates at all was not measured. The compiler may keep
  the hasher and the bytes on the stack.
* The profile was taken at 10 subscribers per channel. That larger channels
  do not change the picture is arithmetic: 16 bytes for each subscriber, next
  to one socket write for each.

### Compression spike

Not scheduled ([#93](https://github.com/EthanY33/wirefan/issues/93), 8 h),
because nobody has reported a bandwidth problem, and the runs that would
decide it need a server of the demo's class. A flag that ships before those
runs would be frozen for all of 1.x without anyone knowing whether it helps.

`--compression=off|no-context-takeover|context-takeover` mapped to
`AcceptOptions.CompressionMode`, with `CompressionThreshold` (for example 512
bytes) so small frames skip compression. Load generator options for payload
size and compressibility; runs at 100 and 1 000 connections with 200 B, 2 KB
and 20 KB JSON payloads per mode on the demo VM class, recording CPU, p99
latency, memory per connection (context takeover keeps a window per
connection) and bytes on the wire. The flag ships default `off`, and
`docs/DEPLOY.md` recommends a mode only if it wins, and says whether to leave
it off on 1 to 2 vCPUs.

What to know before building it: the demo does not need it to control its
bill, because `deploy/demo/egress-shape.service` caps its outgoing traffic at
550 kbit/s. The option can still come in any 1.x minor, since it only adds.

## Protocol and API changes

| Change | Kind | Status |
| ------ | ---- | ------ |
| `cmd/loadtest`: `samples=` in `SUMMARY`; `scripts/bench.sh`: `PUBLISHERS=0` | Tooling | v1.1 |
| `cmd/loadtest --json`, `cmd/loadtest --hold` | Tooling | left out |
| `cmd/loadtest` flags `--subs-per-channel`, `--zipf`, payload options | Tooling | not scheduled |
| `wirefan_fanout_queue_depth`, `wirefan_fanout_enqueue_wait_seconds` | New metrics | not scheduled |
| `--compression` | New flag, default off | not scheduled |
| permessage-deflate negotiated when enabled | `docs/PROTOCOL.md` 2 updated; clients that do not offer it are unaffected | not scheduled |

## Compatibility impact

What shipped changes tooling only. The rest would be additive. With
`--compression=off` (the default), the handshake is unchanged. The frame
encoding change is guarded by a golden test so event bytes do not change.
Performance characteristics are not covered by `docs/COMPATIBILITY.md`, but
every changed number is recorded with its raw files under `results/`.

## Task breakdown

| Order | Issue | Est. | Status |
| ----- | ----- | ---- | ------ |
| 1 | [#52](https://github.com/EthanY33/wirefan/issues/52) Microbenchmarks | 6 h | not scheduled |
| 2 | [#53](https://github.com/EthanY33/wirefan/issues/53) Load generator histogram | 5 h | v1.1 |
| 3 | [#88](https://github.com/EthanY33/wirefan/issues/88) Queue depth metric | 3 h | not scheduled |
| 4 | [#89](https://github.com/EthanY33/wirefan/issues/89) Hot channel and large fan-out | 6 h | not scheduled |
| 5 | [#90](https://github.com/EthanY33/wirefan/issues/90) Idle memory | 6 h | v1.1 |
| 6 | [#91](https://github.com/EthanY33/wirefan/issues/91) Allocation removal | 8 h | not scheduled |
| 7 | [#92](https://github.com/EthanY33/wirefan/issues/92) Multi-core scaling | 8 h | not scheduled |
| 8 | [#93](https://github.com/EthanY33/wirefan/issues/93) Compression spike | 8 h | not scheduled |

Issue 1 comes before 6, and 3 before 4. Wall-clock time for benchmark runs is
not included. Multi-core runs need a second machine, which has a cloud cost.

## Test plan

Shipped with v1.1:

* Histogram: `TestHistogramMatchesExactSort` compares the quantiles of one
  million samples with an exact sort, and
  `TestHistogramCountsConcurrentSamples` and `TestStalledPublisherSkipsNothing`
  check that nothing is lost (`cmd/loadtest`).
* Idle memory: `TestIdleRunExits0` in `cmd/loadtest`. The raw files are
  committed under `results/`.

For the items that are not scheduled:

* Microbenchmarks run in under three minutes with `go test -bench=.
  -benchmem ./internal/...`; the bench workflow posts a benchstat table on a
  PR touching `internal/hub`.
* Queue depth: a test asserts both metrics on `/metrics` under
  `--fanout=sharded`; no existing metric changes.
* Hot channel, multi-core and compression results each commit raw files under
  `results/` and a section in `docs/BENCHMARKS.md`.
* Allocation removal: `BenchmarkBroadcast` at 10 000 subscribers reports
  O(1) allocations per publish; a golden test proves byte-identical frames;
  the Subscribe/Sweep race tests pass under `-race`.
* Compression: a handler test proves a deflate-offering client negotiates
  the extension only when the flag enables it.

## Open questions

* Should a full shard queue fail the publish with a new error code instead
  of blocking the publisher's read loop? Decide from the queue-depth data.
* If one worker per hot channel is the bottleneck, is chunked fan-out of a
  large subscriber set across workers worth losing the sharded fanout's
  per-channel serialization? That is a design question for a follow-up.
* Which cloud instance types for the multi-core runs, given that the demo
  runs on an e2-micro? Proposed: one 2-vCPU and one 8-vCPU type, with the
  load generator on a third.
