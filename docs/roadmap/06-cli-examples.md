# 06. CLI and examples

Epic label: `epic:cli-examples`. Estimate: 23 h, of which 11 h shipped in
v1.1 and 12 h are not scheduled.

## Goal

1. Replace the hand-written curl in the runbook with subcommands of the
   binary operators already have. Shipped in v1.1, except for key scopes and
   secret rotation ([03-key-management.md](03-key-management.md)).
2. Give developers a way to watch and publish to a channel from a shell.
   Shipped in v1.1.
3. Provide small runnable examples that show the intended use of private
   channels, the stats channel and the rate limits. Not scheduled.

## Current state

* **Entry point.** `cmd/wirefan/main.go: main` runs a command when the first
  argument is exactly `db`, `keys`, `tail` or `publish`. Every other command
  line goes to the server's flags, as before.
* **Key management.** `wirefan keys` creates, lists and revokes keys on a
  running server, and `docs/DEPLOY.md` section 6 uses it. A key with scopes
  and a new secret for a key still need curl.
* **Shell access to channels.** `wirefan tail` and `wirefan publish`. A
  server or a script that has the key's secret can also publish with one HTTP
  request (`docs/PROTOCOL.md` 13.1).
* **Examples.** There is no `examples/` directory. `web/client.js` (about
  1,500 lines) is the only sample application and is specific to the demo.
  `clients/js/examples/token-route.mjs` is the server half of private-channel
  auth, as a file to copy. `docs/PROTOCOL.md` 6 documents the read-only
  `_wirefan-stats` channel and 9 documents the rate limits.

## Shipped in v1.1

The commands share how they read arguments and end
(`cmd/wirefan/command.go`): status 0 if they did what was asked, 1 if not.
`docs/COMPATIBILITY.md` lists them, so their names, flags and JSON output stay
for all of 1.x. `wirefan db` is in [04-operability.md](04-operability.md).

### `wirefan keys`

[#75](https://github.com/EthanY33/wirefan/issues/75).

```
$ wirefan keys create --name app
id      01HKQ8M9F7XPQVJZ4YCZ7G3W2A
secret  3f6c...e1

$ wirefan keys list
ID                          NAME  CREATED               REVOKED
01HKQ8M9F7XPQVJZ4YCZ7G3W2A  app   2026-11-20T10:02:11Z  -

$ wirefan keys revoke 01HKQ8M9F7XPQVJZ4YCZ7G3W2A
revoked
```

Flags: `--admin-addr` (default `127.0.0.1:6060`), `--state-dir`, and `--json`
for `create` and `list`. The token comes from `WIREFAN_ADMIN_TOKEN` or the
state directory. A missing token is an error with the path it looked at,
never a generated token. Built differently from the plan, or settled while
building:

* It is a client of the admin API and never opens the key database, because
  only the running server can close the connections of a key it revokes. It
  uses no proxy.
* The warning that the secret is shown only once goes to stderr. The list is
  sorted by id, so the oldest key comes first.
* If the secret cannot be printed, `create` names the new key, so that it can
  be revoked.
* A helper for an SSH tunnel to a remote admin listener was left out, as
  proposed. That stays with the operator.

### `wirefan tail` and `wirefan publish`

[#86](https://github.com/EthanY33/wirefan/issues/86).

```
$ wirefan tail --url wss://demo.example.com --key 01HKQ8M9... demo
{"channel":"demo","data":{"n":2},"id":"01HKQ8N2...","type":"event"}

$ echo '{"n":2}' | wirefan publish --url wss://demo.example.com --key 01HKQ8M9... demo -
```

Built differently from the plan:

* `tail` does not reconnect. It exits with 1 and prints the close code, so a
  loop in a shell can start it again.
* The secret for a `private-` or `presence-` channel comes from the
  environment variable `WIREFAN_KEY_SECRET`. There is no `--token-secret`,
  because other users of a machine can read the arguments of a program.
* `publish` always uses a WebSocket. A script that wants the HTTP endpoint
  can call `POST /v1/publish` with curl.
* `publish` waits until its own event comes back and prints it. That proves
  that the message went out, also on a server that sends no publish ack.
* Both print the control characters U+007F to U+009F in a message as escapes,
  because some terminals take them for commands.
* They share a small helper in `cmd/wirefan/channel.go`, because there is no
  Go client ([05-client-sdks.md](05-client-sdks.md)).

## Not scheduled

The issue of this item is closed. Its design is kept here in full, together
with what turned up after it was written.

### Examples

Not scheduled ([#87](https://github.com/EthanY33/wirefan/issues/87), 12 h),
because it adds three sample apps, a Node backend and a required CI job to
maintain, and nothing shows that anybody needs them.

| Example | Shows |
| ------- | ----- |
| `examples/chat` | Node backend with a signing route and a browser page on a `private-room-*` channel through `authorize`. The key secret never reaches the browser. |
| `examples/dashboard` | A static page subscribed to `_wirefan-stats`, plotting connections, channels, published and dropped from the payload fields in `docs/PROTOCOL.md` 6. |
| `examples/cursors` | Multiplayer cursors throttled to 20 Hz per tab with coalescing, with a README showing the budget math against the per-connection and per-key limits in `docs/PROTOCOL.md` 9. |

Each example has its own README, runs from a fresh clone, starts with one
command against `wirefan --dev --allowed-origins=*`, and avoids a build step
where possible. The main README links to them. A required CI job builds the
server, boots it, and runs a headless smoke script per example: connect,
subscribe, receive one event.

What to know before building them:

* The gap that mattered is closed. The server half of private-channel auth is
  `clients/js/examples/token-route.mjs`, tested against the real server. The
  chat example should use that route and not bring a second one.
* The demo page already covers most of the other two. It shows connections,
  channels, published and dropped live (`onStats` in `web/client.js`), and it
  is a worked example of staying inside the limits (`PULSE_MAX`).

## Protocol and API changes

None on the wire. New CLI surface:

| Command | Kind | Status |
| ------- | ---- | ------ |
| `wirefan keys create/list/revoke` | New subcommand | v1.1 |
| `wirefan tail`, `wirefan publish` | New subcommands | v1.1 |

## Compatibility impact

Additive under `docs/COMPATIBILITY.md` ("Minor releases may add commands,
flags and variables"). Running the server with flags only is unchanged and
covered by `cmd/wirefan/main_test.go`. Examples are documentation and carry
no promise.

## Task breakdown

| Order | Issue | Est. | Status |
| ----- | ----- | ---- | ------ |
| 1 | [#75](https://github.com/EthanY33/wirefan/issues/75) `wirefan keys` | 6 h | v1.1 |
| 2 | [#86](https://github.com/EthanY33/wirefan/issues/86) `wirefan tail` and `wirefan publish` | 5 h | v1.1 |
| 3 | [#87](https://github.com/EthanY33/wirefan/issues/87) Examples | 12 h | not scheduled |

## Test plan

Shipped with v1.1, in `cmd/wirefan`, against a server started through `run`:

* `keys`: `TestKeysCommand` creates a key, connects with it, lists it without
  its secret, and sees 1008 `key revoked` after the revoke.
  `TestKeysMissingToken` and `TestKeysRefused` cover the errors.
* `tail` and `publish`: `TestPublishReachesTail`, `TestPublishRefused` (a
  `_` channel exits with 1 and `RESERVED_CHANNEL`),
  `TestTailAndPublishPrivateChannel` and `TestTailKeyRevoked`.

For the item that is not scheduled:

* Examples: CI smoke job per example; the cursors example runs two tabs for
  60 s with zero `RATE_LIMITED` errors.

## Known gaps

`wirefan keys` cannot give a key scopes or a new secret, and its table does
not show scopes. [03-key-management.md](03-key-management.md) lists this.

## Open questions

* Should the examples be pinned to a published `@wirefan/client` version or
  to the workspace copy? Workspace until the client is on npm, then the
  published version.
