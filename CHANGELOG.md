# Changelog

All notable changes to this project are documented here.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).
From 1.0.0 on, [`docs/COMPATIBILITY.md`](docs/COMPATIBILITY.md) defines
exactly what that covers.

## [Unreleased]

### Security

- Go toolchain 1.26.12, which fixes five standard-library vulnerabilities
  that govulncheck reports in 1.26.11 (net/http GO-2026-7051 and others,
  plus mime/multipart).
- `--allowed-origins` now refuses every entry that matches all origins unless
  `--dev` is set, not only the literal `*`. `**`, `https://*`, `http://*`,
  `ws://*`, `wss://*` and similar patterns make the server exit at startup
  with an error naming the entry. An entry that is not a valid pattern is
  also refused at startup; before, it made every handshake fail. A setup
  that relied on such a pattern to skip the origin check must now list its
  origins or run with `--dev`.
- Both listeners now give up reading a request, body included, after 15 s,
  and the public listener gives up writing a response after 30 s. A client
  that stalls on a request body, or that sends requests and never reads the
  replies, no longer holds a connection open indefinitely. WebSocket
  connections are not affected, and the admin listener still has no write
  timeout, so `pprof` profiles and traces can run long.
- A request to `/v1/auth/sign` that was open when its API key was revoked
  still got a token if its body arrived later. The key is now checked again
  once the body is in, so a revoke stops such a request too.
- Behind a trusted proxy, every `X-Forwarded-For` header line is now read as
  one list, in order. A proxy that adds its hop as a new header line (for
  example HAProxy's `option forwardfor`) no longer lets a client choose its
  own per-IP connection cap bucket by sending a line of its own first.
- The release workflow publishes only the two binaries its build job makes
  and fails unless the release directory holds exactly those two files, so
  no other artifact from the same run can be added to a release or be
  covered by `SHA256SUMS`.
- `deploy/wirefan.service` runs wirefan in a tighter sandbox: no
  capabilities, only IPv4 and IPv6 sockets, a system call filter, and no
  view of other users' processes. `systemd-analyze security` rates it 1.3
  instead of 5.8, where lower is better. systemd now also creates
  `/var/lib/wirefan` if it is missing. A server that is already set up keeps
  its old unit until `provision.sh` runs on it again, which also rewrites
  the Caddyfile and saves the previous one as `.bak`. See `docs/DEPLOY.md`,
  step 5. An `--admin-addr` that names its interface, such as
  `[fe80::1%wg0]:6060`, then needs a drop-in, which step 9 has.
- The restore steps in `docs/DEPLOY.md` section 8 put the backup in place with
  `install -T` instead of `cp`. The manual rollback in section 7 and the
  automatic one in `deploy.sh` delete `wirefan.db` before they copy the snapshot
  back. If somebody who had broken into wirefan left a link in place of
  `wirefan.db`, all three used to overwrite the file it points to as root and
  give it to wirefan. If you keep a copy of the steps, replace it. A server gets
  the new `deploy.sh` when you copy the current `deploy/` directory to it.
- New API keys get an id that nobody can work out. It came from the same
  generator as the socket and event ids that clients see, which can be
  predicted from a few of them, and the id of a key is enough to connect and
  publish with it. Existing keys keep their id, so replace one if you count on
  nobody knowing its id.

### Added

- `POST /v1/keys/{id}/rotate` gives an API key a new secret. Its id, the open
  connections and the tokens already signed stay as they are, so only your app
  server needs the new secret. Before, the only way to stop a leaked secret was
  to revoke the key, which disconnected every visitor and meant a new id in the
  web page. The old secret works for another 24 hours, or for as long as
  `?grace=` says. After a leak use `?grace=0`, which stops it at once.
  `GET /v1/keys` shows `previous_valid_until` while an old secret still works.
  "Replace the secret of a key" in section 6 of `docs/DEPLOY.md` has the steps
  for a planned change and for a leak.
- An API key can be limited when it is created. `POST /v1/keys` takes
  `scopes`, with `"publish": false` for a key that may only listen and
  `"channel_prefixes"` for one that may use only some channels. Before, any
  visitor of a page could publish to the channels the page listens to, because
  the key id in it is public. A limited key gets the new error code
  `FORBIDDEN_SCOPE` on a WebSocket and `403` from `/v1/auth/sign` and
  `/v1/publish` for what it may not do, and the JavaScript client treats that
  code as final. Existing keys keep full access. "A key that can only listen"
  in section 6 of `docs/DEPLOY.md` shows how to set this up for a web page, and
  section 13.2 of `docs/PROTOCOL.md` has the rules.
- `POST /v1/publish` lets an app server publish with one HTTP request. Before,
  it had to keep a WebSocket open and subscribe to the channel first. The
  request takes the id and the secret of an API key, as `/v1/auth/sign` does,
  and the body `{"channel": ..., "data": ...}`. It works on `private-` and
  `presence-` channels too and answers `202` with the id of the event. Of the
  rate limits only the one of the API key applies, and above it the answer is
  `429`. Section 13.1 of `docs/PROTOCOL.md` has all the answers.
- A client can ask for an answer when it publishes on a WebSocket. It adds a
  `ref`, a string of its own choice, to the `publish` frame. If the server
  accepts the publish, only that client gets the new `published` frame with
  the `ref` and the id of the event. If not, the `error` frame has the `ref`.
  Before, a successful publish got no answer, and of two publishes to one
  channel nobody could tell which one an error was about. Nothing changes for
  a client that sends no `ref`. Section 5.7 of `docs/PROTOCOL.md` has the
  rules.
- JavaScript client: `publishWithAck(channel, data)` publishes, waits for that
  answer and resolves with the id of the event, or rejects with the reason why
  that publish was refused. `publish()` works as before. Against a server up
  to 1.0.2 the call always times out, although the message goes out.
  `clients/js/README.md` says what each outcome means.
- `WIREFAN_KEY_IP_RATE` and `WIREFAN_KEY_IP_BURST` limit how much of one API
  key's message budget a single client address may use, so one visitor cannot
  use up a key that many people share, such as a public demo key. The address
  that goes over gets `RATE_LIMITED`, and everyone else on the key is not
  affected. Off unless you set the rate. Before turning it on, read the notes
  in `deploy/.env.example`: `WIREFAN_TRUSTED_PROXIES` has to be right.
- Seven flags set limits that used to be built in: `--key-rate` and
  `--key-burst` for one API key, `--conn-publish-rate` and
  `--conn-publish-burst` for one connection, `--max-channels-per-conn`,
  `--max-subscribers-per-channel` and `--max-frame-bytes`. Each defaults to
  the value it always had. A value outside its range is an error at startup
  that names the flag and the range. "Tuning limits" in section 10 of
  `docs/DEPLOY.md` says what raising each one costs.
- `--slow-consumer-policy` decides what happens to a client that falls
  behind: `disconnect` (the default, as before), `drop-oldest` or
  `drop-newest`. With a drop policy the client stays connected and is not
  told that it missed messages, on any channel.
  `wirefan_messages_dropped_total` counts them under the new reasons
  `drop_oldest` and `drop_newest`. A client that takes nothing, or very
  little, for 10 seconds is still disconnected. See "Clients that fall behind"
  in section 10 of `docs/DEPLOY.md`.
- The metric `wirefan_rate_limited_total` counts the requests that a rate
  limit refused, by whose limit it was (`scope`: `conn`, `key_ip` or `key`)
  and by kind (`op`: `publish` or `control`).
- The metric `wirefan_conn_closed_total` counts the connections that have
  ended, by `reason`: `client`, `message_too_big`, `slow_consumer`,
  `key_revoked`, `shutdown`, `liveness` or `write_timeout`. Section 9 of
  `docs/DEPLOY.md` explains each one and has three example queries to alert
  on.
- Every reason of `wirefan_upgrade_rejected_total` and of
  `wirefan_messages_dropped_total` is on `/metrics` from the start, with the
  value 0, so `rate()` and `increase()` no longer miss the first refusal or
  drop.
- `wirefan tail --key ID CHANNEL` prints every event on a channel, one JSON
  object per line. Control characters in it are escaped, so that a message
  cannot give commands to your terminal. `wirefan publish --key ID CHANNEL JSON`
  sends a message and waits until the server sends it back, so its exit status
  tells a script whether the message went through. `--url` names the server
  (default `ws://127.0.0.1:8080`). On `private-` and `presence-` channels both
  need the secret of the key in the new variable `WIREFAN_KEY_SECRET`.
- `wirefan keys create --name NAME`, `wirefan keys list` and
  `wirefan keys revoke ID` manage API keys on a running server, without a
  `curl` request written by hand. Only a key with `scopes` and a new secret
  still need one, and section 6 of `docs/DEPLOY.md` has both. The commands
  find the admin token where the server keeps it and never print it. `--json`
  prints the server's answer for a script. In the Docker image,
  `wirefan keys revoke ID` manage API keys on a running server, so the admin
  API no longer needs a `curl` request written by hand. They find the admin
  token where the server keeps it and never print it. If the admin listener is
  not on `127.0.0.1:6060`, pass its address with `--admin-addr`. `--json` prints
  the server's answer for a script. In the Docker image,
  `docker exec wirefan /wirefan keys create --name app` works as it is.
- `wirefan db backup [--db-path FILE] DEST` copies the key database to a new
  file while the server keeps running, and checks the copy.
  `wirefan db check FILE` says whether a file is an intact key database that
  this version can open, with its schema version and number of keys. Backups
  and rollbacks in `docs/DEPLOY.md` no longer need the `sqlite3` package, and
  the commands also work in the Docker image, which has no shell.
- `GET /v1/ready` on the public listener, for uptime monitors. It answers
  `200` `ready`, `503` `draining` during shutdown, and `503`
  `key store unavailable` when the key database cannot be read or does not
  answer within a second. While it cannot be read, every new connection is
  refused, but `/v1/health` still answers `200`. `/v1/health` itself has not
  changed.
- The log now records API key changes and failed admin logins: one line for
  each key created (`key.create`), given a new secret (`key.rotate`) or revoked
  (`key.revoke`), and a warning for each request without the right admin token
  (`admin.auth_failed`).
  Each carries `audit=true` and the caller's address, never a secret or a
  token. Control characters and Unicode noncharacters in a key name or a path
  are logged as `?`. `docs/DEPLOY.md` section 10 lists the fields and how to
  filter for them.
- `--log-level` (`debug`, `info`, `warn` or `error`; default `info`) and
  `--log-format` (`text` or `json`; default `text`). `debug` adds a line
  with the error that ended each connection, and `json` writes one object
  per line. Without the flags, log lines look as before.
- `clients/js/examples/token-route.mjs`, a route for your app server that
  decides who may join a `private-` or `presence-` channel and gets the token
  from wirefan for those who may. Copy it and give it your own access check.
  `clients/js/README.md` shows it in a Next.js app and says how to call it
  from Express.
- `scripts/bench.sh` with `PUBLISHERS=0` measures the memory and goroutines
  that an idle connection costs: about 53 KB of memory. `docs/BENCHMARKS.md`
  has the figures and the commands under "Idle connections". The raw files of
  every run now name the server build they tested.

### Changed

- The first start of this version migrates the key database, and older
  versions refuse to open it after that. Going back to one needs the copy from
  before the upgrade, which `deploy.sh` makes: see "Manual rollback" in section
  7 of `docs/DEPLOY.md`. If you upgrade without `deploy.sh`, copy the database
  first (section 8).
- Passing an extra argument to `wirefan` is now an error that names the
  argument. Flags stop at the first non-flag argument, so before this every
  flag after one (for example `--allowed-origins a.com b.com --dev`, written
  with a space instead of a comma) was silently ignored.
- `POST /v1/keys` answers `400` when something follows the JSON object in the
  body. It used to be ignored, and a brace in the wrong place can put the new
  `scopes` there. The key would then have had full access.
- When the key store cannot be read, `/v1/connect` and `/v1/auth/sign` now
  answer `503` with `key store unavailable` instead of `401`. The failure is
  logged, and on `/v1/connect` it is counted in
  `wirefan_upgrade_rejected_total` under `reason="store_error"` instead of
  `reason="bad_key"`. Unknown and revoked keys still get `401`. Clients
  should retry a `503` with backoff. See `docs/PROTOCOL.md`.
- The per-connection send queue holds 320 messages instead of 64, and once
  it holds 64 it accepts another only while the queued bytes stay within
  1 MiB. The first 64 messages are accepted at any size, so the most one
  connection can queue is still 64 messages of 64 KiB, about 4 MiB.
- A subscribe token is now refused with `AUTH_FAILED` when the last character
  of its signature is not the one the server issued. Three other characters
  used to pass there as well. That was harmless, because a token works only
  once however it is spelled, and every token the server issues still works.
- An entry in `WIREFAN_TRUSTED_PROXIES` that is not an IP address or CIDR is
  now named in a warning at startup. It used to be dropped without a word,
  and behind that proxy the limit of 200 connections per client IP then
  applied to all clients together. The server still starts.
- The log gets at most one `ws upgrade failed` warning a second, after the
  first ten since the start. There was one for every failed upgrade, so anybody
  who knew the id of a key could write as many as they liked, and journald then
  drops other lines of the same service, such as those about API key changes.
- JavaScript client: `authorize()` now has a deadline, `authorizeTimeoutMs`
  (default: the value of `ackTimeoutMs`). If it does not settle in time the
  attempt fails with the new `AuthorizeTimeoutError`, which a resubscribe
  reports and retries.
- JavaScript client: it now stops for good when the server revokes or refuses
  its API key. Before, it redialed forever and a pending `connect()` never
  settled. The `closed` event has two new reasons for this: `key-revoked`,
  when the key is revoked while the client is connected, and `auth-failed`,
  when the server answers `401` `invalid key`. A TypeScript `switch` that has
  to cover every `closed` reason needs both. Upgrade the server before the
  client. Up to 1.0.2 it also answers `401` `invalid key` while it cannot read
  its key database, and the client would then stop although the key is valid.
  With the new option `fetch: false` it keeps retrying.
- JavaScript client: from the second failed dial in a row on, it also sends a
  plain `GET` to the connect URL to learn why it is refused, and
  `reconnecting` events carry a `hint` when the reason is the per-IP
  connection cap (`ip-cap`) or a server that is shutting down (`draining`).
  The new option `fetch` takes the function to send it with, or `false` to
  send none. With an injected `webSocket` nothing is sent unless `fetch` is
  given. If your page has a Content-Security-Policy, allow the `https://`
  form of the server's address in `connect-src` too, next to the `wss://`
  one.
- The `401`, `429` and `503` refusals of `/v1/connect` now carry
  `Access-Control-Allow-Origin: *`, so that a page on another origin can read
  the reason too. They hold no secret, and no other reply has the header.
- JavaScript client: in a browser, a client that is waiting to reconnect now
  tries again within about a second when the network comes back, its tab
  becomes visible again or the page returns from the back/forward cache.
  Before, it always waited for its next retry, up to 19 s away. The attempts
  are then counted from 1 again, also toward `maxAttempts`, and
  `reconnecting` fires again with the shorter delay. If it happens during a
  dial, the count starts over once that dial has failed. The new option
  `eventTarget` names the object to listen on, or turns this off with `false`.

### Fixed

- The nightly backup in `docs/DEPLOY.md` section 8 copied the same old file
  every night, because only the copy was scheduled and not the snapshot it
  copies. Restoring that file would lose newer API keys and make revoked ones
  valid again. The job there now takes a new snapshot on every run and fails
  when the snapshot fails. If you set up the old one, replace it, and delete
  `/tmp/wirefan-snapshot.db` on the server, which every user there can read.
- Binary WebSocket data frames are no longer treated as protocol JSON.
  `readPump` now answers them with `{"type":"error","code":"BAD_FRAME",
  "message":"binary frames are not supported"}` and does not call
  `handle`, so a binary payload that happens to be valid JSON (for example
  a subscribe) creates no subscription. The connection stays open, matching
  `docs/PROTOCOL.md` §2 and §7. Conformance fix for the text-only
  transport rule.
- Subscribers that were reading normally were closed with `1008` when a
  burst of publishes outran their send queue, or when they took a while to
  answer a keepalive ping. The server now keeps draining a connection's send
  queue while a ping waits for its pong, and yields after each admitted
  publish so readers can drain during a burst. A burst of more than 64
  messages totalling more than 1 MiB can still close a subscriber on a slow
  link or a busy host; `docs/PROTOCOL.md` section 9 lists the remaining
  cases.
- A client that was reading could be closed with `1008` after it had sent many
  requests at once that the server refused, for example over a rate limit. The
  `error` answers filled its send buffer, and the next event found no room. With
  `--conn-publish-rate` and `--key-rate` raised, one short pause of a busy
  publisher was enough. An `error` frame is now left out while as many messages
  wait for the client as its own requests can bring it at once (264 by default).
  `wirefan_rate_limited_total` still counts every request that a rate limit
  refused. See section 11 of `docs/PROTOCOL.md`.
- JavaScript client: a channel refused with `SUBSCRIBE_FAILED` on
  resubscribe is now kept and retried with backoff (with a fresh token on
  private channels) instead of being dropped, since the server sends it only
  when a subscribe loses a race with the registry sweeper.
- JavaScript client: unsubscribing one handle, or a refused duplicate
  `subscribe()`, no longer tears down a channel that other handles still
  hold or cancels a pending resubscribe retry. Handles with no handler, or
  given the same function, are now counted separately.
- JavaScript client: after a reconnect, one `authorize()` call that never
  settled kept every later channel from resubscribing, with no error and no
  retry. Channels are now restored side by side.
- JavaScript client: after a reconnect, a channel could stay silent although
  its handle was active. This happened when the app unsubscribed from it and
  subscribed again before the resubscribe was answered, and the server refused
  that last subscribe for the moment, for example with `RATE_LIMITED`. Every
  later `subscribe()` to the channel then returned an active handle that got
  nothing until the next reconnect. The client now asks the server again. In the
  same situation, a resubscribe that is refused for good no longer ends the new
  subscription with it.
- JavaScript client: an `authorize()` call that fails only after its connection
  has dropped no longer counts against the next one. `subscribe()` rejected
  with that error although the client had restored the channel by then, and the
  server went on sending messages that nobody received. The call now takes the
  restored channel over, as `clients/js/README.md` says. After `close()` such a
  failure no longer fires an `error` event.
- JavaScript client: `close()` now also ends a `subscribe()` that is waiting
  for `authorize()`. Before, it settled only once that call did, so a call that
  never settled left it open for good.
- JavaScript client: a value in the `reconnect` option that is there but
  `undefined` now means the default, as in every other option. Before,
  `maxAttempts: undefined` closed the client for good after its first failed
  dial, and with an undefined delay it dialed a server that was down again and
  again without a pause.
- JavaScript client: in a TypeScript app with `strict` on, the `webSocket`
  option now takes the browser's `WebSocket` and the class of the `ws`
  package. Both worked when the app ran, but did not compile.
- JavaScript client: `connect()` called in a `disconnected` listener resolved
  at once, although the client was offline. It now resolves when the client is
  connected again. If the client closes before that it rejects, so catch the
  error there, because Node exits on one that nothing handles.
- JavaScript client with the `ws` package as `webSocket`: calling `close()`
  while a dial was still out, or a dial that reached `handshakeTimeoutMs`,
  ended the whole Node process with an unhandled `error` event. The client
  now handles that event.
- JavaScript client on Node 22: a dial that fails is noticed right away.
  Node 22 reports it with an `error` event and no `close`, so the client used
  to wait out `handshakeTimeoutMs` (10 s) before each retry.
- The `authorize` examples in `README.md` and `clients/js/README.md` did not
  look at the status of the answer. When the token route failed for a moment
  with a JSON body, the client subscribed without a token, which wirefan
  refuses, and gave the channel up. If you copied one of them, copy it again:
  it now returns an empty string for a `403` and throws for any other failure,
  so that a resubscribe is retried. Both use the path and field names of the
  new route, so check those against your own.
- `deploy/deploy.sh` no longer leaves wirefan stopped, or with a truncated
  binary, when saving the previous binary or installing the new one fails
  (for example on a full disk). The binary is installed through a temporary
  file and a rename, and each failing step restarts the service on the
  unchanged binary where possible and exits with a `FATAL` message.
- `provision.sh` and `deploy.sh` start on the server when `deploy/` was copied
  from a checkout on Windows. Git for Windows gave these files Windows line
  endings by default, and both then ended with
  `env: 'bash\r': No such file or directory`. A checkout that you already have
  keeps them, so commit any changes of your own in `deploy/`, and then run
  `git rm -r deploy` and `git checkout HEAD -- deploy` once. Copy the folder in
  Git Bash: the `scp` that comes with Windows drops the execute permission of
  the scripts. See `docs/DEPLOY.md`, step 5.
- The early-reopen command documented in `deploy/demo/egress-guard` now
  works: it creates a marker that makes the guard ignore the cap for the
  rest of the month, where before the guard stopped the services again at
  its next 15 s check. Markers from earlier months are removed.
- The demo page no longer grows without bound from forged sender ids: it
  keeps at most 32 peers it has only heard about, lets recent pulses run at
  most 2 ahead of the server's connection count, and rescans peers at most
  twice per frame. The first pulse from a new sender is still drawn from its
  place in the diagram.
- The demo page printed the code of a server error twice, as in
  `LIMIT_SUBSCRIBERS: LIMIT_SUBSCRIBERS: max subscribers per channel`. It now
  prints it once.
- When the limit on connections per address keeps a visitor out of the demo
  page, the page still says so after it stops trying. It used to change to
  "Could not reach the server" after about 50 seconds.
- On a phone 320 px wide, the status in the header of the demo page no longer
  covers the end of the name while it says "Connecting", "Reconnecting" or
  "Key rejected".
- The load generator (`cmd/loadtest`) could lose latency samples in a large
  run without saying so, and it skipped the publishes that came due while a
  write was blocked. It now counts every sample, and it sends those publishes
  late and times them from when they were due, so a stalled publisher shows up
  as higher latency. The `SUMMARY` line ends with the number of `samples`. A
  `--rate` of 0 or less is refused with a message instead of a panic. No
  published benchmark number was affected.
- The demo page says so when its key is revoked while it is open. It used to
  retry eight times and then report that it could not reach the server.

## [1.0.2] - 2026-11-16

A patch release that rebuilds on a patched Go toolchain. The protocol, HTTP
API, flags, environment variables, metric names and key database are
unchanged.

### Security

- Go toolchain 1.26.11, which fixes standard-library vulnerabilities that
  govulncheck reports in 1.26.8 (net/http GO-2026-6859 and others, plus
  crypto/tls, crypto/x509 and mime/multipart).

### Changed

- `scripts/bench.sh` no longer writes each cell's generated admin token into
  the recorded docker command in `results/`.
- `github.com/prometheus/client_golang` 1.25.0. The JS client's development
  dependencies (vite, vitest, source-map-js) are updated; the vendored
  `web/wirefan-client.js` is unchanged.

### Added

- `ROADMAP.md` and per-epic plans under `docs/roadmap/` for v1.1 to v1.3.

## [1.0.1] - 2026-09-23

A patch release: a new demo page and a harder default deployment. The
protocol, HTTP API, flags, environment variables, metric names and key
database are unchanged.

### Security

- `deploy/provision.sh` installs a drop-in for Caddy's own unit
  (`caddy.service.d/harden.conf`, from `deploy/caddy-hardening.conf`) that
  drops the stock unit's `CAP_NET_ADMIN`, makes the system read-only to
  Caddy except `/var/lib/caddy`, and gives Caddy's admin API a unix socket
  in a `0700` runtime directory instead of `127.0.0.1:2019`, where any
  local process, wirefan included, could rewrite the proxy. Provisioning
  now restarts Caddy instead of reloading it, since a reload cannot reach
  a Caddy whose admin API is moving; `systemctl reload caddy` works as
  before afterwards.
- `deploy/wirefan.service` denies the cloud metadata address
  `169.254.169.254`, so code execution in wirefan cannot fetch the host's
  cloud credentials, and rate-limits wirefan's journal output.

### Added

- `deploy/demo/` and `docs/DEPLOY.md` Appendix D: what the public demo
  runs because its API key is public, an egress rate cap that bounds a
  month's traffic under the host's free allowance and a backstop that
  restores the cap and stops serving if a month's egress still passes a
  limit.

### Changed

- The demo page at `/` leads with a live fanout diagram instead of a
  three-panel console. With `?key=` in the URL it connects and subscribes on
  load, retrying a subscribe the shared key briefly refuses with jittered
  backoff. "Send a pulse" animates each publish from its sender into the hub
  and out to every tab confirmed on the channel; "Open a second tab" and
  "Copy link" (the share sheet on touch devices) invite the two-tab test, and
  a three-step line ends in "That was a fanout". Tabs in the same browser
  find each other over BroadcastChannel with no publishes, other tabs are
  placed by the `_from` of their pulses, and the rest of the server's
  `_wirefan-stats` count is drawn dimmed as "counted by the server", never
  as a delivery. Only validated pulses reach the first screen: any other
  payload shows as "Custom message from ·XXXX", its text kept to the raw
  frames. A key the server refuses gets its own message (one
  `GET /v1/connect` after a failed first dial tells a 401 from the per-IP
  cap, a restart or a server that is down). Pulses are capped at 4 per
  second per tab and nothing is published on a timer, since every visitor
  shares the demo key. The socket id, endpoint, raw frames with sizes and
  close codes, the `@wirefan/client` calls the page made, server stats with
  a publishes-per-second sparkline, limits and a custom publish form moved
  into a tabbed "Under the hood" panel; the 50-socket stress button now
  needs `&dev=1`.

### Fixed

- The README diagrams no longer show light gray corners: the Figma
  exports had baked the canvas color into the area outside each frame's
  rounded corners, which is now transparent.

## [1.0.0] - 2026-09-23

1.0.0 is the stability release. The wire protocol (`v1`), the HTTP API,
the command-line flags, the environment variables, the metric names and the
on-disk key database are now covered by Semantic Versioning, as listed in
[`docs/COMPATIBILITY.md`](https://github.com/EthanY33/wirefan/blob/v1.0.0/docs/COMPATIBILITY.md). Getting there meant a
release pipeline, a client library, an operations story, and an audit of
the whole codebase that found and fixed two serious bugs before they could
reach a 1.x user: healthy idle connections were dropped every 60 seconds,
and a crafted `socket_id` could stretch a subscribe token to a second
private channel.

### Security

- Subscribe tokens could be made to verify for a different private channel.
  The MAC input joined its fields with `|` without escaping and
  `POST /v1/auth/sign` did not validate `socket_id`, so an app server that
  passed a browser-supplied `socket_id` through could be tricked into
  signing a token that also opened another `private-` or `presence-`
  channel. The MAC input is now unambiguous (length-prefixed fields), the
  token's `jti` must be 32 lowercase hex characters, and `/v1/auth/sign`
  rejects a `socket_id` that is not a ULID and a channel that is not a valid
  `private-`/`presence-` name. Tokens are still opaque strings in the same
  format; any issued by an older server stop verifying, which a restart
  already caused.
- Revoking an API key now closes that key's open WebSocket connections with
  close code 1008 and reason `key revoked`. Before, a revoked key's live
  sockets kept working until they disconnected on their own.
- One connection could exhaust its API key's shared rate budget with junk
  subscribe or unsubscribe frames and lock out every other client on the
  key. Per-connection limits now apply first (20 subscribe or unsubscribe
  frames a second with a burst of 64, and the existing 50 publishes a second
  with a burst of 100) and answer with `RATE_LIMITED_CONN`; a frame they
  reject spends none of the key's budget.
- Outbound frames were HTML-escaped, so a 60 KB publish of `<` reached every
  subscriber as a 360 KB event, a sixfold amplifier applied before the
  fanout copies it. Events, acks and errors are now encoded without HTML
  escaping, and an error frame no longer echoes a channel name too long to
  be valid.
- A publish whose payload was not valid UTF-8 was relayed inside text
  frames, which RFC 6455 requires browsers to treat as fatal, so one such
  publish from a non-browser client disconnected every browser on the
  channel. Frames that are not valid UTF-8 now get `BAD_JSON` and are not
  relayed.
- The per-IP connection cap counts an IPv6 client by its /64 prefix, so
  rotating addresses within one allocation no longer avoids it.
- Go toolchain 1.26.8, which fixes standard-library vulnerabilities that
  `govulncheck` reported as reachable from wirefan on 1.26.5. Removing the OpenTelemetry hook (see Removed)
  drops gRPC and with it the last reachable advisory. CI now runs
  `govulncheck` on every change.

### Added

- `@wirefan/client` in `clients/js`: a zero-dependency TypeScript client
  for browsers and Node 22+ with reconnect (exponential backoff and jitter),
  automatic resubscription that re-authorizes private channels with fresh
  tokens, awaitable subscribe and unsubscribe, typed errors and a bounded
  connect handshake (`handshakeTimeoutMs`). The demo page is rebuilt on it.
  It is versioned separately (0.x) and not yet published to npm.
- Error frames carry optional `op` and `channel` fields naming the request
  they answer, so a client can match an error to the subscribe, unsubscribe
  or publish that caused it. Additive within protocol `v1`. `channel` is
  left out when the offending name is longer than 128 bytes.
- `wirefan --version`, stamped with the release tag at build time. The
  startup log line includes it too.
- Release binaries for linux/amd64 and linux/arm64, built natively on each
  architecture, smoke-tested, published with `SHA256SUMS`, and with the
  minimum glibc of each binary listed in the release notes.
- `deploy/provision.sh` takes a fresh Ubuntu 24.04 VPS to a running,
  TLS-terminated service, and `deploy/deploy.sh` upgrades it: checksum
  verification, a snapshot of the previous binary and key database, a health
  check, and automatic rollback of both if the check fails.
  `docs/DEPLOY.md` is a provider-agnostic runbook built around them, with
  appendices for Docker, Cloudflare Tunnel and the Cloudflare proxy.
- Versioned SQLite schema with a transactional, forward-only migration
  runner. A v0.2.0 database is adopted in place; a database from a newer
  wirefan, or one wirefan did not create, is refused without being
  modified.
- CI jobs for the JavaScript client (unit and end-to-end tests against a
  server built from the same commit, plus a check that the demo's vendored
  copy is current) and for `govulncheck`. A tag only releases after the full
  CI suite passes.
- `docs/COMPATIBILITY.md`, `SECURITY.md` with private vulnerability
  reporting, `CONTRIBUTING.md`, issue and pull-request templates, and
  Dependabot.
- README diagrams designed in Figma: architecture, message lifecycle,
  private-channel token flow, release pipeline, upgrade and rollback, and a
  benchmark chart.

### Changed

- Metric renames, before names are frozen: `wirefan_connections_total` is
  now `wirefan_connections`, and `wirefan_channels_total` is now
  `wirefan_channels`. Both are gauges, and the `_total` suffix is reserved
  for counters. Update dashboards that use the old names. Every collector
  now has help text.
- `wirefan_channels` reports the live channel count from the registry.
  It previously read 0 forever.
- Re-subscribing to a channel the connection already holds succeeds without
  a token, including on `private-` and `presence-` channels.
- `deploy/wirefan.service` binds the public listener to `127.0.0.1:8080`
  behind Caddy, and the shipped Caddyfile no longer overwrites
  `X-Forwarded-For`, so the Cloudflare trusted-proxy setup works as
  documented.
- The demo page uses the same dark palette and mark as the README visuals,
  and `docs/demo.gif` is re-recorded from a 1.0 build.
- `--help` exits 0.
- Release notes come from this changelog instead of an auto-generated list.

### Fixed

- A client that sent no data frames for 60 seconds was disconnected even
  while answering every ping, because pongs did not reset the read
  deadline. Healthy idle connections now stay open; a peer that does not
  answer a ping within 10 seconds is disconnected.
- When a pump exited on an error (an oversized message, for example), the
  server sent a close frame but left the TCP connection open. Every exit
  path now closes the socket.
- Shutdown closed connections one at a time and could take about five
  seconds per unresponsive peer, well past the 30 second drain window.
  Connections are now closed concurrently and force-closed when the window
  ends. A peer that stalls in the middle of a frame can no longer wedge a
  close handshake and keep its socket open. New connections are refused
  once shutdown starts (`/v1/connect` answers 503), so clients that redial
  right after the 1001 no longer hold every shutdown open for the full 30
  seconds, and a slow drain can no longer make an ordinary stop exit with
  status 1.
- A subscribe that raced the channel sweeper could fail with
  `SUBSCRIBE_FAILED`; channels are now removed from the registry in the
  same step that marks them deleted.
- Refusing a foreign database in WAL mode could checkpoint its WAL into the
  main file. The pre-open inspection is now read-only and leaves a refused
  file untouched. The schema version and table list are read in one
  transaction, so a concurrent opener's migration cannot trigger a false
  refusal.
- `_wirefan-stats` events use ULID ids like every other event.
- `@wirefan/client`: a channel was dropped for good if its automatic
  resubscribe failed transiently (transient failures now retry with
  backoff; only definitive refusals drop the channel); errors could be
  attributed to the wrong pending request; a pending unsubscribe waited for
  a timeout instead of settling on its own error; a subscribe that raced a
  reconnect could leave an orphaned channel or bind its handle to the wrong
  record; the `connected` event reported `reconnected: true` on a first
  connection after a failed dial; a token minted for a dead socket could be
  sent after a reconnect; and a connect could hang forever on an upgrade
  that never produced a `connected` frame.
- `deploy/provision.sh` did not reload Caddy when run without `--binary`,
  and re-running it overwrote hand edits and did not restart the service.
- `make release-local` failed on Linux with rootful Docker, and now names
  its artifacts the way the release workflow does.
- `scripts/bench.sh` lost its failure diagnostics when the load generator
  failed, and profiling runs overwrote the committed profiles.
- Documentation was corrected in many places against the code, including
  the heartbeat and close-code contract, the token format, error-frame
  semantics, rate limits, backpressure policies, deployment topology and
  benchmark parameters.

### Removed

- The OpenTelemetry hook. It was only ever called with an empty endpoint
  and nothing could enable it, but it linked OpenTelemetry and gRPC into
  the binary.

## [0.2.0] - 2026-08-06

The headline of this release is evidence. v0.1.0 described a server; v0.2.0
measures one. Every performance figure now published traces to a raw output
file committed under `results/`, and every one of those runs reconciles the
load generator's sent count against the server's own
`wirefan_messages_published_total` counter.

### Added

- SQLite key persistence as the default store, selectable with `--store`
  and `--db-path`. API keys now survive a restart.
- `--registry` (`sync-map` | `sharded`) and `--fanout` (`per-conn` |
  `sharded`) implementation selection. The pluggable strategies were always
  present in the code but could not be chosen at runtime, which made the
  benchmark matrix meaningless and the swappability claim unverifiable.
- `WIREFAN_IP_CAP` environment override for the per-IP connection cap.
- Read-only client subscribe to the `_wirefan-stats` system channel, so the
  demo's live stats panel shows real values. Publishing to it is still
  rejected, and every other underscore-prefixed channel remains reserved.
- Published benchmark results across a `Fanout x Registry` matrix at 100,
  1,000 and 5,000 connections, plus the default configuration at 500, with
  43 raw output files, CPU and heap profiles, and a reproducible
  `docker run --cpus=1 --memory=6g` methodology.
- A recorded demo showing real two-tab fan-out with live stats.
- CI build badge and this changelog.

### Changed

- The default store is now SQLite rather than in-memory. Pass
  `--store=memory` for the previous behavior. Pre-1.0, so this default
  change lands in a minor release, but it is a behavior change worth noting.
- Benchmark methodology now spreads publishers across a pool of API keys.
  The previous single-key design meant the per-key rate limiter (100 msg/s,
  burst 200) was the thing being measured rather than the fan-out engine.
- Latency output is reported in microseconds instead of truncating to `0s`.

### Fixed

- The web demo never worked. `web/client.js` sent `event` where the server
  expects `type`, so subscribe and publish failed end to end.
- `deploy/Dockerfile` could not boot as the nonroot user because the state
  directory was not writable.
- The systemd unit and the benchmark script omitted required flags.
- The benchmark script accepted zero-throughput cells as results. It now
  exits nonzero when a cell produces no throughput or the server dies.
- The load generator silently swallowed dial and handshake failures. It now
  reports attempted, connected, dial_failed, sub_failed and died_early, for
  subscriber-only connections as well as publishers.
- `ShardedPool` had a Broadcast/Close race and no shutdown hook. `Fanout`
  now has `Close`, wired into the server's shutdown path, and the
  goroutine-leak invariant is proven under both fanout strategies.
- CI pinned Go 1.25 while `go.mod` targets 1.26, which would have failed on
  the first push.
- Documentation contradicted the code in several places: the ordering
  guarantee, the admin-token flow, the subscribe-token wire format, and the
  architecture diagram's own labels.

### Removed

- A fabricated performance claim on the social card that was never measured.
- The Centrifugo head-to-head benchmark section.
- Placeholder benchmark rows pending hardware that did not exist.
- The unused `ErrKeyRevoked` sentinel.

### Security

- Go toolchain and dependency updates. `govulncheck` reports no findings.

## [0.1.0] - 2026-05-07

Initial release. Single-binary Go WebSocket fan-out server with channel-based
pub/sub, HMAC-bound subscribe tokens with replay protection, per-subscriber
FIFO delivery, graceful drain, Prometheus metrics and zero runtime
dependencies.

[Unreleased]: https://github.com/EthanY33/wirefan/compare/v1.0.2...HEAD
[1.0.2]: https://github.com/EthanY33/wirefan/compare/v1.0.1...v1.0.2
[1.0.1]: https://github.com/EthanY33/wirefan/compare/v1.0.0...v1.0.1
[1.0.0]: https://github.com/EthanY33/wirefan/compare/v0.2.0...v1.0.0
[0.2.0]: https://github.com/EthanY33/wirefan/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/EthanY33/wirefan/releases/tag/v0.1.0
