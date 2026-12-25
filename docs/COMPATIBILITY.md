# Compatibility promise

wirefan follows [Semantic Versioning](https://semver.org). This page says
exactly what the version number protects, so you can upgrade within 1.x
without reading every diff.

In short: anything a client, an app server, an operator script or a
dashboard can observe from outside the process is covered. A change that
would break one of them waits for 2.0. Internals are not covered.

## Covered in 1.x

A **patch** release (1.0.x) only fixes bugs. A **minor** release (1.x.0)
may add things. Neither removes or renames anything below, or changes what
it means.

### Wire protocol v1

Specified in [`PROTOCOL.md`](PROTOCOL.md).

- The `/v1/connect` endpoint and the `connected.version` value `"v1"`.
- Frame types and their fields: `connected`, `subscribe`, `subscribed`,
  `unsubscribe`, `unsubscribed`, `publish`, `published`, `event`, `error`.
  `published` and the optional `ref` of `publish` and `error`
  (`PROTOCOL.md` §5.7) are additive in a minor release: a client that sends
  no `ref` never gets either.
- Error `code` values and WebSocket close codes. New codes such as
  `BAD_FRAME` (binary inbound frames refused per `PROTOCOL.md` §2) and
  `FORBIDDEN_SCOPE` (only for an API key that was created with `scopes`,
  `PROTOCOL.md` §13.2) are additive in minor releases; clients already treat
  an unknown code as a failure of the operation it answers.
- Channel naming rules, including the `private-`, `presence-` and `_`
  prefixes.
- The keys of `_wirefan-stats` event payloads.
- The subscribe token is an opaque string. Its internal layout may change
  in any release; only wirefan produces and reads it.

Minor releases may add optional fields to frames, new error codes and new
frame types. Clients must ignore fields they do not recognize and treat an
unknown error code as a failure of the operation it answers. A breaking
protocol change would ship as `v2` on a new path (`/v2/connect`) in a 2.0
release, with a published schedule for retiring `v1`.

### HTTP API

- Paths, methods and authentication schemes of `/v1/health`, `/v1/ready`,
  `/v1/auth/sign`, `/v1/publish`, `/v1/keys`, `/v1/keys/{id}` and
  `/v1/keys/{id}/rotate`.
- Status codes and JSON field names of their responses. Minor releases may
  add response fields.
- What the `scopes` of an API key allow (`PROTOCOL.md` §13.2). An upgrade
  never gives an existing key more or less access.
- `/metrics` and `/debug/pprof/*` stay on the admin listener.

### Command line and environment

- Every flag: `--listen`, `--admin-addr`, `--allowed-origins`, `--dev`,
  `--store`, `--db-path`, `--registry`, `--fanout`, `--version`,
  `--log-level`, `--log-format`, `--key-rate`, `--key-burst`,
  `--conn-publish-rate`, `--conn-publish-burst`,
  `--max-channels-per-conn`, `--max-subscribers-per-channel`,
  `--max-frame-bytes`, `--slow-consumer-policy`.
- Every environment variable: `WIREFAN_ADMIN_TOKEN`, `WIREFAN_STATE_DIR`,
  `WIREFAN_TRUSTED_PROXIES`, `WIREFAN_IP_CAP`, `WIREFAN_KEY_IP_RATE`,
  `WIREFAN_KEY_IP_BURST`, and `WIREFAN_KEY_SECRET`, which only
  `wirefan tail` and `wirefan publish` read.
- Their default values.
- These commands: their names, flags, arguments, default values and exit
  status, which is 0 if they did what was asked and 1 if not.
  - `wirefan db backup [--db-path FILE] DEST` and `wirefan db check FILE`.
  - `wirefan keys create --name NAME`, `wirefan keys list` and
    `wirefan keys revoke ID`, all with `--admin-addr` and `--state-dir`.
    With `--json`, `create` and `list` print what `POST /v1/keys` and
    `GET /v1/keys` answer.
  - `wirefan tail CHANNEL` and `wirefan publish CHANNEL JSON`, both with
    `--url` and `--key`. If JSON is `-`, `publish` reads the message from
    standard input. Each `event` frame they print is one line, with the JSON
    that the server sent. Only the control characters U+007F to U+009F are
    written as escapes, such as `\u009b`, which does not change the value.
    `tail` exits with 0 after an interrupt (SIGINT or SIGTERM) and with 1 if
    anything else ends it.

Minor releases may add commands, flags and variables.

### Prometheus metrics

- Metric names and label names exposed on `/metrics` under the
  `wirefan_` prefix. Minor releases may add metrics and label values.
- Go runtime and process metrics come from the Prometheus client library
  and follow its versioning, not wirefan's.

### Data on disk

- A key database written by any 1.x release opens in every later 1.x
  release. Schema upgrades run automatically at startup, inside a
  transaction, and never lose keys.
- Downgrades are not supported once a newer release has migrated the
  schema: an older binary refuses a database newer than it understands,
  rather than guessing. `deploy/deploy.sh` snapshots the database before an
  upgrade and restores it on an automatic rollback.
- The admin token file format (one line, the token) does not change.

## Not covered

- Go packages under `internal/`. They cannot be imported from outside the
  module and change freely.
- Log line wording and structure, and the wording and layout of what commands
  print, apart from JSON.
- Performance characteristics. Numbers in
  [`BENCHMARKS.md`](BENCHMARKS.md) describe one measured setup.
- The embedded demo page served at `/`.
- The `@wirefan/client` JavaScript API in `clients/js`, which has its own
  0.x version and may change in a minor version until its own 1.0. It speaks
  wire protocol v1, so every 1.x server works with it.
- Build and deploy scripts under `deploy/` and `scripts/`, beyond what
  [`DEPLOY.md`](DEPLOY.md) documents as the supported procedure.

## Scope of 1.x

1.x is a single-process server. Running several wirefan processes behind
a load balancer with shared fanout (through Redis or otherwise), presence
membership events, and message history are design changes rather than
additions, so they are out of scope for 1.x.
