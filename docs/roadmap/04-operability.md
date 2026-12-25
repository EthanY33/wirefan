# 04. Operability

Epic label: `epic:operability`. Estimate: 54 h, of which 41 h shipped in
v1.1 and 13 h are not scheduled.

## Goal

Let an operator tune, observe, probe, audit, back up and install wirefan
without editing source, installing extra tools or guessing:

1. Ship the flags `docs/DESIGN.md` section 14 lists as "Not in 1.0".
   Shipped in v1.1.
2. Count every refusal and expose enough metrics to alert on. Shipped in
   v1.1, except for failed logins on the public listener
   ([01-abuse-resistance.md](01-abuse-resistance.md)).
3. Distinguish liveness from readiness. Shipped in v1.1.
4. Record admin actions and failed admin logins in a structured log.
   Shipped in v1.1.
5. Validate configuration without booting, and give the env-only knobs
   flags. v1.1 only warns about bad entries at startup. The rest was left
   out.
6. Back up and inspect the key database with the binary itself. Shipped in
   v1.1.
7. Publish a signed container image. Not scheduled.
8. Write down the tracing design before any tracing code returns. Not
   scheduled.

## Current state

* **Limits and policy.** Seven flags set the limits (`conn.Limits` in
  `internal/conn/conn.go`), and `--slow-consumer-policy` sets what happens
  to a client that falls behind. Still built in are the rate for subscribes
  and unsubscribes per connection, the byte bounds of the send queue, and
  the keepalive and write timers.
* **Metrics.** `internal/metrics/prom.go` counts what the rate limits refuse
  and why connections end. There is no dashboard or alert rule file in the
  repository. `docs/DEPLOY.md` section 9 has three example queries.
* **Health.** `/v1/health` reports only draining. `/v1/ready` also reads the
  key store.
* **Logging.** Key changes and failed admin logins leave an `audit=true`
  line. `--log-level` and `--log-format` exist.
* **Config.** `WIREFAN_IP_CAP` and `WIREFAN_TRUSTED_PROXIES` are read inside
  `internal/server/upgrade.go: NewUpgradeHandler` and have no flags. A bad
  value in either is a warning at startup. There is no way to validate
  configuration without starting the server.
* **Database tooling.** `wirefan db backup` and `wirefan db check`. The
  runbook no longer uses the `sqlite3` CLI.
* **Release.** `.github/workflows/release.yml` builds two Linux binaries and
  an unsigned `SHA256SUMS`. `docs/DEPLOY.md` (Appendix A) and
  `deploy/README.md` describe only a local `docker build`.
* **Tracing.** Removed for 1.0 (`docs/DESIGN.md` 11, commit `0a8a114`).
  `docs/DESIGN.md` 13 and 14 defer it. No `docs/rfcs/` directory exists.

## Shipped in v1.1

### Limits and policy flags

[#49](https://github.com/EthanY33/wirefan/issues/49) and
[#50](https://github.com/EthanY33/wirefan/issues/50). `docs/DEPLOY.md`
("Tuning limits" and "Clients that fall behind") says what each flag costs.

| Flag | Default | Accepts |
| ---- | ------- | ------- |
| `--key-rate`, `--key-burst` | 100, 200 | 1 to 1 000 000, 1 to 4096 |
| `--conn-publish-rate`, `--conn-publish-burst` | 50, 100 | 1 to 1 000 000, 1 to 4096 |
| `--max-channels-per-conn` | 64 | 1 to 4096 |
| `--max-subscribers-per-channel` | 10000 | 1 to 1 000 000 |
| `--max-frame-bytes` | 65536 | 1024 to 1 048 576 |
| `--slow-consumer-policy` | `disconnect` | `disconnect`, `drop-oldest`, `drop-newest` |

Any other value fails at startup with a message naming the flag and what it
accepts. Built differently from the plan:

* There is no `--send-buffer`. A send queue that is shorter than a burst the
  limits allow disconnects clients that are reading, so its length follows
  from the bursts (`Limits.sendQueueSlots`) and no flag can make it shorter.
  It holds 320 messages by default. The 64 that this plan gave was already
  out of date.
* There are no `--conn-control-rate` and `--conn-control-burst`. The rate is
  fixed at 20 a second, and the burst follows `--max-channels-per-conn`. A
  flag for the rate would only add something, so it can still come.
* The struct has `WithDefaults()` instead of `DefaultLimits()`. A field that
  is 0 means its default.
* `wirefan_messages_dropped_total` also counts an ack or error frame that
  `drop-oldest` removes from the queue. One that finds the queue full is not
  counted.
* There is no policy per channel (see the open questions) and no slow reader
  option in `cmd/loadtest`, because a Go test covers that case.

### Metrics

[#51](https://github.com/EthanY33/wirefan/issues/51). `docs/DEPLOY.md`
section 9 explains every value.

| Metric | Type | Labels |
| ------ | ---- | ------ |
| `wirefan_rate_limited_total` | counter | `scope` = `conn`, `key_ip`, `key` and `op` = `publish`, `control` |
| `wirefan_conn_closed_total` | counter | `reason` = `client`, `message_too_big`, `slow_consumer`, `key_revoked`, `shutdown`, `liveness`, `write_timeout` |

* Every series that has labels is on `/metrics` at 0 from the start, so
  `rate()` sees the first event. No label carries a key id or an address.
* There is no reason `protocol`. A client that breaks the protocol counts as
  `client`.
* The Grafana dashboard, `alerts.yml` and the `promtool` step were left out.
  Nothing in the supported setup runs Grafana or Prometheus, and a dashboard
  cannot be checked without them. Three example queries in `docs/DEPLOY.md`
  take their place.
* `wirefan_replay_cache_entries` was left out, because that cache only holds
  the tokens of the last few minutes. So was `wirefan_build_info`, because
  `--version` and the first log line already say it.
* `wirefan_sign_requests_total` belongs to the sign throttling in
  [01-abuse-resistance.md](01-abuse-resistance.md) and is not scheduled.

### Readiness and healthcheck

[#68](https://github.com/EthanY33/wirefan/issues/68). `GET /v1/ready` on the
public listener answers `200 ready`, `503 draining` or `503 key store
unavailable`. `GET /v1/health` is unchanged.

* The check looks up a key id that cannot exist, as `/v1/connect` would, and
  then reads one key (`Store.Probe`), both within one second. The planned
  `SELECT 1` would pass on a damaged database. Damage that only affects other
  keys can still go unnoticed, and `wirefan db check` finds that.
* The `wirefan healthcheck` subcommand and the Docker `HEALTHCHECK` were left
  out. A check built into the image would mark a container that listens on
  another port unhealthy after an upgrade within 1.x.

### Audit log and log format

[#69](https://github.com/EthanY33/wirefan/issues/69). `docs/DEPLOY.md`
section 10 lists the events (`key.create`, `key.rotate`, `key.revoke` and
`admin.auth_failed`), their fields and how to find them, and has the two
flags `--log-level` and `--log-format`.

* The events come from a small helper in `internal/server/rest.go`, not from
  an `internal/audit` package.
* `sign.denied` and `upgrade.rejected` were left out. Anybody can send bad
  credentials to the public listener, so they stay out of the log, and
  refused upgrades are counted by reason instead. Without them there is
  nothing to sample.
* `key.list` changes nothing, and there are no request ids in the code, so
  neither is logged.
* Event and field names are not covered by the 1.x promise. `docs/DEPLOY.md`
  says so next to them.

### Config flags, file and check

[#77](https://github.com/EthanY33/wirefan/issues/77). Only the warning
shipped: every entry in `WIREFAN_TRUSTED_PROXIES` that is not an address or a
CIDR is named in a line at startup. Before, it was dropped without a word,
and the per-IP cap then counted all clients behind that proxy as one.

The rest was left out. Both variables work under systemd and in Docker, no
need for more has been shown, and each new flag would be frozen for all of
1.x. The design, in case it is needed:

`--ip-cap` and `--trusted-proxies` flags, falling back to `WIREFAN_IP_CAP`
and `WIREFAN_TRUSTED_PROXIES`. `--config <file.json>`: a flat JSON object
whose keys are flag names, applied before command-line parsing. Precedence:
command line, then config file, then env var, then default. JSON only, to
avoid a new dependency. `--check-config` resolves everything, fails on a
malformed trusted-proxy entry or an out-of-range number, prints the resolved
configuration with secrets redacted, and exits 0 or 1.

### Database subcommands

[#78](https://github.com/EthanY33/wirefan/issues/78). The code is in
`internal/store/maintenance.go` and `cmd/wirefan/db.go`.

| Command | Behavior |
| ------- | -------- |
| `wirefan db backup [--db-path FILE] DEST` | `VACUUM INTO` a new file with mode 0600, while the server may be running. Refuses a file that exists, checks the copy, and deletes it if anything fails. |
| `wirefan db check FILE` | The schema check that the server makes at startup, `PRAGMA integrity_check` and a count of the keys. Prints the schema version and the newest one this binary supports. |

* `db version` was left out, because `check` prints it.
* `db restore` was left out. The documented steps (stop, copy, start) work,
  and telling whether a running server still holds the file is the risky
  part of such a command.
* The systemd timer with retention was left out. A copy on the same disk is
  lost with the server, so in `docs/DEPLOY.md` section 8 another machine runs
  the nightly job.

## Not scheduled

The issues of these two items are closed. Their design is kept here in full,
together with what turned up after it was written.

### Container image and signatures

Not scheduled ([#79](https://github.com/EthanY33/wirefan/issues/79), 8 h),
because nobody has asked for a ready-made image, and it adds a published
package, signing and a scan gate to look after on every release. The
supported install is the release binary, and `deploy/Dockerfile` builds an
image for anyone who wants one.

A job in `release.yml` builds `ghcr.io/ethany33/wirefan:<tag>`, `:1.<minor>`
and `:latest` for `linux/amd64` and `linux/arm64` from `deploy/Dockerfile`
with the `VERSION` build argument. Because the binary uses cgo SQLite,
images are built natively per architecture and merged into one manifest
(the release workflow already builds natively per architecture). Provenance
and SBOM attestations are attached; the image and `SHA256SUMS` are signed
keylessly with cosign using the workflow's OIDC identity; a Trivy or Grype
scan gates the push; a hyphenated rc tag exercises the whole path as a
prerelease. The pushed image is smoke tested (`--version`, then `/v1/ready`)
before the release is marked. `docs/DEPLOY.md` and README get the
`docker run` and `cosign verify` commands.

What to know before building it:

* Until then `SHA256SUMS` stays unsigned. If only one piece comes back, take
  GitHub's build attestation for the two release binaries. It is worth the
  most and needs neither a secret nor a registry, but only a pushed release
  tag can prove that it works.
* The owner has to approve publishing `ghcr.io/ethany33/wirefan`, push an rc
  tag, and make the package public in GitHub's package settings.

### Tracing RFC

Not scheduled ([#80](https://github.com/EthanY33/wirefan/issues/80), 5 h).
Tracing was removed on purpose in commit `0a8a114`. `docs/DESIGN.md` 11 and
13 say that it waits for real production traffic and for a collector to send
it to. There is neither yet, so a design written now would be a guess.

`docs/rfcs/0001-tracing.md`, linked from `docs/DESIGN.md` 13. Decides: span
set (upgrade, subscribe with auth check, publish with fanout recorded as
links or events rather than per-subscriber spans, sign); sampling defaults;
attribute allowlist (no payloads, no secrets, bounded cardinality); W3C
`traceparent` propagation through the WebSocket handshake and REST sign; and
the build mechanism, a `tracing` build tag so the default release binary
carries no SDK. A thin `internal/trace` interface with a no-op default lets
call sites compile either way. The deliverable includes a spike measurement:
default binary size delta (expected zero) and tagged-binary publish latency
overhead from `cmd/loadtest`.

What to know before writing it:

* `docs/DESIGN.md` 14 already says that a wired exporter would be an
  addition, so it could land in a 1.x minor. The RFC should say which of its
  pieces that covers and which would wait for 2.0.
* The RFC answers the tracing question in `docs/DESIGN.md` 13, so that entry
  changes with it.

## Protocol and API changes

| Change | Kind | Status |
| ------ | ---- | ------ |
| The limit flags above, `--slow-consumer-policy`, `--log-format`, `--log-level` | New flags, defaults equal to the behavior of 1.0 | v1.1 |
| Subcommands `db backup` and `db check` | New | v1.1 |
| `GET /v1/ready` on the public listener | New path | v1.1 |
| Metrics above, `wirefan_messages_dropped_total{reason="drop_oldest\|drop_newest"}` | New metrics and label values | v1.1 |
| `--ip-cap`, `--trusted-proxies`, `--config`, `--check-config` | New flags | left out |
| `ghcr.io/ethany33/wirefan` image | New artifact | not scheduled |

## Compatibility impact

Every change is an addition under `docs/COMPATIBILITY.md`: new flags whose
defaults reproduce 1.0, new metrics and label values, a new path. Existing
flag-only invocations behave identically; subcommands are recognized only
when `os.Args[1]` is a known subcommand name, and no existing flag value can
be such a bare word in that position. Log wording, audit event names
included, is not covered by the promise.

## Task breakdown

| Order | Issue | Est. | Status |
| ----- | ----- | ---- | ------ |
| 1 | [#51](https://github.com/EthanY33/wirefan/issues/51) Metrics | 7 h | v1.1 |
| 2 | [#49](https://github.com/EthanY33/wirefan/issues/49) Limit flags | 7 h | v1.1 |
| 3 | [#50](https://github.com/EthanY33/wirefan/issues/50) Policy flag | 5 h | v1.1 |
| 4 | [#68](https://github.com/EthanY33/wirefan/issues/68) Readiness | 4 h | v1.1 |
| 5 | [#69](https://github.com/EthanY33/wirefan/issues/69) Audit log and log format | 5 h | v1.1 |
| 6 | [#77](https://github.com/EthanY33/wirefan/issues/77) Startup warning, without the config flags, file and check | 6 h | v1.1 |
| 7 | [#78](https://github.com/EthanY33/wirefan/issues/78) Database subcommands | 7 h | v1.1 |
| 8 | [#79](https://github.com/EthanY33/wirefan/issues/79) Container image and signatures | 8 h | not scheduled |
| 9 | [#80](https://github.com/EthanY33/wirefan/issues/80) Tracing RFC | 5 h | not scheduled |

## Test plan

Shipped with v1.1:

* Flags: `TestParseFlagsLimits` and `TestLimitFlagsReachConns` in
  `cmd/wirefan`, `TestConfiguredLimits` and `TestSendQueueFollowsLimits` in
  `internal/conn`.
* Policy: `TestParseFlagsSlowConsumerPolicy` in `cmd/wirefan`,
  `TestPolicyCountsDrops` and `TestDropPoliciesKeepSlowReaderConnected` in
  `internal/conn`.
* Metrics: `TestExpositionNamesAndHelp` in `internal/metrics`,
  `TestRateLimitedCounted` and `TestConnClosedReason` in `internal/conn`.
* Readiness: `TestReady` in `internal/server`, with a store that fails and
  with a damaged SQLite file.
* Audit and logging: `TestAuditAdminEvents` in `internal/server`, which also
  scans the output for secrets and tokens, and `TestLogFlags` in
  `cmd/wirefan`.
* Config: `TestTrustedProxiesWarnsOnBadEntry` in `internal/server`.
* Database: `internal/store/maintenance_test.go` and
  `cmd/wirefan/db_test.go`.

For what is not built:

* Config: precedence test (flag over file over env over default);
  `--check-config` exits non-zero on a malformed proxy entry and never
  prints secrets.
* Release: an rc tag publishes a runnable image for both architectures;
  `cosign verify` passes with the documented identity; existing binary
  assets are unchanged.

## Known gaps

* While the key store cannot be read, every lookup that fails writes its own
  `lookup key` error line, with no limit (`upgrade.go`, `rest.go` and
  `health.go` in `internal/server`). In a flood of requests journald then
  drops other lines of the service, the audit lines included.
* The number of connections is capped per client IP, but not in total. A cap
  can be chosen from what an idle connection costs, which is measured in
  [BENCHMARKS.md](../BENCHMARKS.md#idle-connections).
* With `--conn-publish-burst` and `--max-channels-per-conn` both near their
  maximum of 4096, the answers to refused requests can fill the 1 MiB send
  buffer of a client. The next event then disconnects it although it is
  reading. At the defaults 56 messages of room are left for events.
* `docs/DEPLOY.md` (Appendix A) says how to take a backup out of a container,
  but not how to restore one into it.

## Open questions

* Should a full sharded fanout queue keep blocking the publisher, or fail
  the publish with a new error code? It blocks today. The queue-depth metric
  in [07-performance.md](07-performance.md) would show how often that
  happens, but it is not scheduled.
* `--max-subscribers-per-channel` above 10 000 is untested, and
  `docs/DEPLOY.md` says so. The large-fanout benchmark in
  [07-performance.md](07-performance.md), which is not scheduled either,
  should run before anybody relies on more.
* Should the per-channel REST attribute for the slow-consumer policy from the
  original spec follow? It needs a channel-attribute store that does not
  exist; not proposed for 1.x.
