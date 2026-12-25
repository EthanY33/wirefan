# 08. Testing

Epic label: `epic:testing`. Estimate: 45 h, of which 24 h shipped in v1.1
and 21 h are not scheduled.

## Goal

Find the bugs the hand-picked test suite cannot, and make what CI finds
visible:

1. Inputs nobody thought of (fuzzing), platform differences, and regressions
   in the load generator and the demo page. Shipped in v1.1.
2. Timing flakes and slow leaks. Not scheduled.
3. Coverage and lint findings in CI. Not scheduled.

## Current state

* **Fuzzing.** `FuzzHandle` in `internal/conn` covers what a client can send
  on a WebSocket, and `FuzzVerifyToken` in `internal/auth` covers subscribe
  tokens. Their seeds run with every `go test`, and
  `.github/workflows/fuzz.yml` searches for more.
* **Sharded shutdown.** `TestRunBootsWithShardedSelections` in `cmd/wirefan`
  starts and stops a whole server on the sharded fanout. The tests in
  `internal/server/shutdown_test.go` use `fanout.NewPerConn()` only.
  `Server.Shutdown` (`internal/server/server.go`) says that the pool must
  close after `Drain`, which no test checks.
* **Lint.** No `.golangci.yml`; CI runs golangci-lint v2.11.4 with the
  default linter set, and `make lint` is a bare `golangci-lint run`.
* **Coverage and flakes.** No coverage step in CI (`docs/DESIGN.md` 14 "Not
  in 1.0" notes the spec's 70 percent gate is not enforced), and no job that
  repeats the tests. The 65 s `TestKeepaliveIdleReaderOutlivesOldCutoff`
  (`internal/conn/pumps_test.go`) runs in every CI run on Linux. Per-package
  coverage has not been measured.
* **Platforms.** CI builds and race-tests on Ubuntu 24.04, amd64 and arm64,
  and on Windows. macOS is not tested, and `CONTRIBUTING.md` says so.
* **Load generator.** `cmd/loadtest/main_test.go` checks its exit statuses,
  except 4 (nothing was sent), and its `SUMMARY` line. `scripts/bench.sh`
  does not run in CI.
* **Demo page.** `clients/js/test/demo-page.test.ts` opens it in Chrome on
  every pull request.
* **No soak.** Leak coverage is the two goroutine tests in
  `internal/server/leak_test.go`: 1,000 connections that come and go, on both
  fanouts, and connections closed by a revoke and by `Drain`. Nothing runs
  for hours or watches heap and file descriptors over time.

## Shipped in v1.1

### Fuzzing

[#54](https://github.com/EthanY33/wirefan/issues/54) and
[#55](https://github.com/EthanY33/wirefan/issues/55). `FuzzHandle` passes any
bytes to `Conn.handle`, for a key with full access and for one that may only
listen, and checks every frame that comes out against `docs/PROTOCOL.md`.
`FuzzVerifyToken` lets only the one valid token pass, and only once. Built
differently from the plan, or settled while building:

* `FuzzValidateChannelName` and `FuzzMarshalFrame` were dropped, because
  `FuzzHandle` checks both through real frames. `FuzzMacPayloadInjective` was
  dropped, because the length prefixes already make the MAC input unambiguous
  and `TestMACPayloadUnambiguous` covers the known cases.
* `TestTokenRejectsChangedByte` changes every byte of 20 tokens to every byte
  that might still pass there, instead of sampling 10 000 tokens. It found
  that three other characters passed as the last one of the signature. The
  server now refuses them. Every token it issues still works, also with a
  line break behind it.
* `TestReplayCacheOneWinner` uses one token from 64 goroutines at the same
  moment, and exactly one may pass.
* The seeds are in the code and not under `testdata/fuzz`. An input that
  fails is committed there together with its fix (`CONTRIBUTING.md`).
* The workflow runs each target for 60 s on pull requests that touch
  `internal/conn`, `internal/auth`, `go.mod` or the workflow, and on demand.
  It has no schedule, because this code only changes through pull requests.
  It is not required: a random find should be seen, but should not block a
  merge that has nothing to do with it.
* `FuzzHandle` builds its `Conn` by hand. A change that makes `handle` need
  another field, or send another kind of frame, has to extend it.

### Load generator in CI

[#59](https://github.com/EthanY33/wirefan/issues/59).
`cmd/loadtest/main_test.go` starts the load generator as a program of its own
against a real upgrade handler, and checks exit status and `SUMMARY`. Built
differently from the plan:

* It is a Go test and not `scripts/smoke-loadtest.sh`. It runs with
  `go test ./...`, on Windows too, and needs no job of its own.
* A pool that holds only a bad key exits with 2, because no connection at all
  is checked first. Status 3 needs a pool that mixes good and bad keys, or a
  subscribe that fails. This plan had that wrong.
* `bench.sh` itself still does not run in CI. It needs Docker and measures
  for minutes.

`shellcheck` runs in the `check-script` job on the scripts under `scripts/`
and `deploy/`.

### Platform matrix

[#76](https://github.com/EthanY33/wirefan/issues/76). The `build` job is a
matrix over `ubuntu-24.04`, `ubuntu-24.04-arm` and `windows-latest`, each
with `go build` and `go test -race`. The required `check` job passes only if
all three do.

* `-short` is set on Windows only, which leaves out the 65 s test there.
  Lint and the `go mod tidy` check run on one leg, because a Windows checkout
  has other line endings.
* macOS was left out. It is neither shipped nor documented as supported.
* `release.yml` builds on the same two Ubuntu runners and runs no tests of
  its own, because it calls `ci.yml` for the tagged commit first.

### Demo browser test

[#70](https://github.com/EthanY33/wirefan/issues/70).
`clients/js/test/demo-page.test.ts` starts the real binary and opens the page
in Chrome, one browser context per visitor. It covers the scenarios of the
plan (connect, a pulse from one visitor to another, the limit of four a
second, a revoked key, recovery after a restart), and the reasons why the
server can refuse the page. Built differently from the plan:

* It is part of the client's tests, not a project under `web/test`. It drives
  the installed Chrome through `playwright-core`, so no browser is downloaded
  or cached.
* It runs in the `client-js` job and has blocked merges from the start. A
  check that cannot fail the build tends to be ignored.
* `scripts/check.sh` leaves it to CI. `CONTRIBUTING.md` has the command to
  run it after a change to `web/` or `clients/js/src`.

## Not scheduled

The issues of these four items are closed. Their design is kept here in full,
together with what turned up after it was written.

### Shutdown race tests

Not scheduled ([#56](https://github.com/EthanY33/wirefan/issues/56), 4 h),
because no bug is known and the risky parts have direct tests.
`internal/fanout/sharded_test.go` closes the pool while broadcasts run,
`internal/hub/hub_test.go` covers connections that are refused during
shutdown and after a revoke, and `internal/server/leak_test.go` covers
`CloseKey` and `Drain`. What is left would stress an opt-in fanout during
shutdown, when every client is being disconnected anyway.

Shutdown tests parameterized over both fanouts: continuous publishes from N
clients while `Server.Shutdown` runs; assert every counted, delivered event
(`wirefan_messages_published_total`) reached each still-connected subscriber
or that subscriber was closed with 1001, no goroutines remain (reusing
`settledGoroutines`), and no send-on-closed-channel under `-race`, in 50
consecutive runs. `hub_stress_test.go`: 200 goroutines doing `Add`/`Remove`
while `Drain` and `CloseKey` run; `Len()` is 0 afterwards and `Add` after
drain always returns the drain close. The test is verified to fail when
`fan.Close` is moved before `Drain`.

What to know before building it:

* There is still no automatic check that the pool closes only after every
  connection is gone. That order was wrong once and was fixed by hand in
  commit `b912cb5`.
* The planned assertion would not catch it reliably. During a shutdown every
  subscriber is closed with 1001, and that already satisfies it.
* A small test would: a fake `Fanout` whose `Close` fails the test unless
  `hub.Len()` is 0. Take this one first.

### Lint config

Not scheduled ([#57](https://github.com/EthanY33/wirefan/issues/57), 4 h),
because it names no bug, and most of the work would be written exceptions. CI
already runs golangci-lint with its default set, and govulncheck.

`.golangci.yml` (v2 format) enabling `gosec`, `errorlint`, `bodyclose`,
`noctx`, `contextcheck`, `copyloopvar`, `prealloc`, `unparam`, `misspell`
and `nolintlint`, with a written reason for each exclusion. Real findings
are fixed in small, separate commits and listed in the pull request;
intentional ones get `//nolint:<linter> // reason`. `make lint` and CI use
the same config, the version stays pinned, and `CONTRIBUTING.md` mentions the
file.

What to know before building it:

* A search by hand found no loose error comparison, no weak randomness and no
  open file permissions in the code that ships. The linters themselves were
  not run, and they can see what a text search cannot.
* Two patterns they will report are deliberate. `marshalFrame` ignores the
  encoder's error, because it writes to memory and the data was already
  parsed as JSON. Database calls without a context are only in the migration
  at startup (`internal/store/migrate.go`).

### Coverage and flake detection

Not scheduled ([#58](https://github.com/EthanY33/wirefan/issues/58), 5 h),
because the flaky tests that turned up were fixed directly (commits
`29db824`, `94ae770`, `77e6866` and `879d43c`). They failed only on busy
machines, so a nightly run could easily have missed them.

1. Measure: `go test -race -coverprofile=cover.out ./...`, per-package
   numbers recorded in the PR.
2. Enforce: a CI step prints `go tool cover -func` and a script checks
   per-package floors set just below the measured values for `internal/conn`,
   `internal/server`, `internal/hub`, `internal/fanout`, `internal/auth` and
   `internal/store`. Floors only move up.
3. Nightly: `go test -race -shuffle=on -count=20 -short ./...`, opening an
   issue on failure.
4. Fix flakes the nightly run finds with a polling helper
   (`eventually(t, cond, timeout)`), not longer sleeps. Fixed settle sleeps,
   such as those of 100 ms in `internal/server/shutdown_test.go`, are the
   first candidates.

What to know before building it:

* The 65 s keepalive test stays in pull request CI. An earlier version of
  step 3 moved it to the nightly job. That would weaken a check that
  `scripts/check.sh` leaves to CI on purpose.
* `docs/DESIGN.md` 14 records that coverage is not enforced, and changes with
  step 2.

### Soak

Not scheduled ([#94](https://github.com/EthanY33/wirefan/issues/94), 8 h),
because no leak has been seen, and everything the plan worries about is swept
or bounded. Used token ids and empty channels are swept every minute, idle
rate-limit entries go after about an hour, and the counts per client IP go
with the connection. `Hub.closedKeys` is never pruned, but it gains one small
entry per revoked key, which only an admin can cause.

Load generator `--churn`: connections dial, subscribe to random channels
from a large name space (including `private-` channels with signed tokens),
publish, and disconnect cleanly or abruptly, with periodic key creation and
revocation through the admin API. `scripts/soak.sh` boots the server (without
Docker, or in Docker with a memory cap), samples `/metrics` every 30 s
(`go_goroutines`, `go_memstats_heap_inuse_bytes`, `process_open_fds`,
`wirefan_connections`, `wirefan_channels`) to CSV, and asserts a bounded slope
after a 5 minute warm-up, with the threshold stated in bytes per minute. A
nightly workflow, which can also be started by hand, runs 30 minutes and
uploads the CSV; one 4 hour result is recorded in `docs/BENCHMARKS.md`.

What to know before building it:

* Nothing measures memory over hours today. A slow leak, or one inside a
  dependency, would first show on a running server. If memory ever creeps up
  there, start with this plan.
* The 4 hour run is wall-clock time and not part of the estimate.

## Protocol and API changes

None. All changes are tests, CI and tooling.

## Compatibility impact

One change to the server came out of the token tests: it refuses a subscribe
token whose last character was altered. Every token it issues still works, so
no client notices. The platform matrix runs in parallel and does not add to
the wall time of a pull request.

## Task breakdown

| Order | Issue | Est. | Status |
| ----- | ----- | ---- | ------ |
| 1 | [#57](https://github.com/EthanY33/wirefan/issues/57) Lint config | 4 h | not scheduled |
| 2 | [#54](https://github.com/EthanY33/wirefan/issues/54) Fuzzing, client messages | 4 h | v1.1 |
| 3 | [#55](https://github.com/EthanY33/wirefan/issues/55) Fuzzing, tokens | 3 h | v1.1 |
| 4 | [#56](https://github.com/EthanY33/wirefan/issues/56) Shutdown race tests | 4 h | not scheduled |
| 5 | [#58](https://github.com/EthanY33/wirefan/issues/58) Coverage and flake detection | 5 h | not scheduled |
| 6 | [#59](https://github.com/EthanY33/wirefan/issues/59) Load generator in CI | 3 h | v1.1 |
| 7 | [#76](https://github.com/EthanY33/wirefan/issues/76) Platform matrix | 6 h | v1.1 |
| 8 | [#70](https://github.com/EthanY33/wirefan/issues/70) Demo browser test | 8 h | v1.1 |
| 9 | [#94](https://github.com/EthanY33/wirefan/issues/94) Soak | 8 h | not scheduled |

## Test plan

Each item is itself a test. On every pull request CI now runs the load
generator tests, the demo page in Chrome and the platform matrix, and the
fuzz targets when the code they cover changes. Lint with the new config,
coverage per package against floors, the nightly shuffle run and the soak
would come with the items that are not scheduled.

## Open questions

* The coverage floors are set from a measurement that has not been taken
  yet (a full `go test -cover ./...` with the cgo SQLite build is slow on
  Windows). The first PR of the coverage item records the numbers.
