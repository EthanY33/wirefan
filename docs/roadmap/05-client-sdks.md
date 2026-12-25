# 05. Client SDKs

Epic label: `epic:client-sdks`. Estimate: 57 h, of which 15 h shipped in
v1.1 and 42 h are not scheduled.

## Goal

1. Make `@wirefan/client` behave correctly at the edges: final answers from
   the server and network changes. Shipped in v1.1. A queue for what an app
   publishes during a reconnect is not scheduled.
2. Cover the server half of private-channel auth. Shipped in v1.1 as an
   example to copy.
3. Make the client installable from npm, with typed payloads and a small
   bundle. Not scheduled.
4. Add first-party React and Go clients that follow the same documented
   semantics. Not scheduled.

## Current state

* **Package.** `clients/js/package.json`: version 0.1.0, `exports` has only
  `"."` with `types` and `import`, `files` is `["dist", "README.md"]`, no
  `publishConfig`. There is no `clients/js/LICENSE`. README.md and
  `clients/js/README.md` say that the client is not on npm, and README.md
  lists npm publishing as out of scope for 1.x.
* **Tests.** `npm test` type-checks `src` and `test`
  (`clients/js/tsconfig.test.json`) before it runs vitest.
* **Reconnect.** `DEFAULT_RECONNECT` in `clients/js/src/index.ts`: 300 ms
  doubling to 15 s, jitter 0.25, `maxAttempts` infinite. The client stops for
  good when the server revokes or refuses its key. A browser event that says
  the network may be back cuts a long wait short.
* **Publish while reconnecting.** `publish()` throws `ConnectionClosedError`
  unless the client is connected, and `publishWithAck()` rejects with it. The
  client README says so.
* **Types.** `EventFrame.data` and `ChannelEvent.data` are `unknown`, and
  `publish(channel, data: unknown)` takes anything.
* **Bundle.** `dist/index.js` is about 65 KB unminified, 14 KB after gzip.
  `web/wirefan-client.js` is the vendored copy. `ci.yml` and
  `scripts/check.sh` both compare it with a fresh build.
* **Server half of auth.** `clients/js/examples/token-route.mjs`, which both
  READMEs use.
* **React.** None. An effect that creates its own client and closes it in its
  cleanup works, also under StrictMode's double mount.
* **Go.** `clients/` contains only `js/`. The Go code that speaks the protocol
  from the client side is `cmd/loadtest/main.go` and `cmd/wirefan/channel.go`
  (`wirefan tail` and `wirefan publish`), both without reconnect.

## Shipped in v1.1

`clients/js/README.md` describes how all of this behaves, under "Reconnect
semantics" and "Private and presence channels". `publishWithAck()` is part of
[02-protocol-api.md](02-protocol-api.md).

### Final answers from the server

[#71](https://github.com/EthanY33/wirefan/issues/71). When no retry can help,
the client stops and `closed` says why:

| What happens | Reason |
| ------------ | ------ |
| Close 1008 `key revoked` on a live connection | `key-revoked` |
| `401 invalid key` when the client dials | `auth-failed` |

A `429` or a `503 draining` does not end it. The `reconnecting` events that
follow carry the `hint` `ip-cap` or `draining`. Built differently from the
plan, or settled while building:

* A refused WebSocket does not say why, so the client sends a plain `GET` to
  the http(s) form of the connect URL. It asks after every failed dial from
  the second in a row on, not only once, because a client that was offline at
  that moment would never learn the reason. One request is out at a time, for
  at most `handshakeTimeoutMs`.
* Only a `401` with the body `invalid key` ends the client. A login proxy in
  front of the server answers `401` too.
* The new option `fetch` takes the function to ask with, or `false` to send
  nothing. With an injected `webSocket` nothing is sent unless `fetch` is
  given.
* The server changed too. The `401`, `429` and `503` refusals of
  `/v1/connect` carry `Access-Control-Allow-Origin: *`, because a page on
  another origin could not read them.
* The demo page lost its own probe and uses the reasons and hints of the
  library.
* `npm test` type-checks the test files since this change. That was the
  useful half of the typed payloads below.

### Network-aware reconnect

[#81](https://github.com/EthanY33/wirefan/issues/81). While the client waits
for its next attempt, an `online` event, a tab that becomes visible again or
a page that returns from the back/forward cache moves that attempt up to the
first backoff step, about 300 ms, but never to within 1 s of the last dial.
Built differently from the plan:

* The option is `eventTarget`, which names the object to listen on or turns
  this off with `false`. There is no `reconnect.onNetworkEvents`.
* The count toward `maxAttempts` starts over together with the backoff. A
  client that had nearly given up would otherwise use its last attempts within
  seconds and close just as the network returns.
* An event during a dial counts once that dial has failed.

### Token route for private channels

[#83](https://github.com/EthanY33/wirefan/issues/83).
`clients/js/examples/token-route.mjs` is a route without dependencies that an
app copies into its server. It asks the app's own `canJoin` who may join a
channel and gets the token from wirefan.

* `canJoin` is required, and only `true` lets a user in. Anything else gets a
  403 without a request to wirefan. When wirefan gives no token the answer is
  502. The route neither logs nor returns the error of a failed request,
  because Node can quote the whole `Authorization` header in it.
* The `authorize` examples in both READMEs now check the status of the
  answer. Before, a route that failed for a moment cost the client the
  channel. The tests run these examples as they are printed.

The planned package entry point was left out, because an example can be used
today and the package is not on npm. The design, to look at again once it is:

Subpath export `@wirefan/client/server`, using global `fetch` only, safe
for Node, Bun, Deno and edge runtimes:

```ts
import { createSigner, authRoute } from "@wirefan/client/server";

const signer = createSigner({ url: "https://wirefan.example.com", keyId, keySecret });
export const POST = authRoute(signer, {
  authorize: async (req, { socketId, channel }) => userCanJoin(req, channel),
});
```

`authRoute` returns a Fetch-API `(Request) => Promise<Response>` handler.
The `authorize` callback is required (no default allow); a denied check
returns 403 without calling `/v1/auth/sign`; sign failures surface as a
typed `SignError` with the HTTP status. Importing the module where `window`
is defined throws a `ConfigurationError`, so the secret cannot be bundled
into a browser build by accident. It should keep what the example does: only
`true` lets a user in, 502 when there is no token, and no error text in an
answer or a log.

## Not scheduled

The issues of these six items are closed. Their design is kept here in full,
together with what turned up after it was written.

### Typed payloads

Not scheduled ([#72](https://github.com/EthanY33/wirefan/issues/72), 5 h),
because `unknown` is the accurate type: any subscriber can publish any JSON
to a channel, unless its key may only listen. A typed channel map would label
the data without checking it. That saves a cast, but it can hide a bad
message.

```ts
type Channels = { "room-1": { msg: string; from: string } };
const c = new WirefanClient<Channels>({ url, key });
c.subscribe("room-1", (ev) => ev.data.msg);   // string
c.publish("room-1", { msg: 1 });              // compile error
```

`WirefanClient<Channels extends Record<string, unknown> = Record<string, unknown>>`;
the default keeps today's untyped behavior. An optional `parse(channel, data)`
hook lets users plug in a validator, such as zod or valibot, without a
dependency. `expectTypeOf` tests pin the exported surface, and the README
gets a typed example.

What to know before building it:

* The type parameter has a default, so it can be added later without breaking
  anyone.
* `publishWithAck()` needs the same types as `publish()`.
* Type-checking the test files, which was part of this item, shipped in v1.1.

### Bundle

Not scheduled ([#73](https://github.com/EthanY33/wirefan/issues/73), 4 h),
because nobody has reported a problem with the size. The client already loads
from a plain module script without a bundler, as the demo page does, and the
Caddyfile in `deploy/` compresses it.

esbuild (dev dependency) adds `dist/wirefan.min.js` (ESM, minified, source
map) and `dist/wirefan.global.js` (IIFE exposing `window.Wirefan`), exposed
as `./min` and `./global` in `exports` plus an `unpkg` field.
`scripts/vendor-web.mjs` vendors the minified build. A CI step fails if the
gzip size of `wirefan.min.js` exceeds the measured baseline plus 10 percent
and writes the number to the job summary. The client README records it.

What to know before building it:

* It adds a build tool, and changes to a minified `web/wirefan-client.js` can
  no longer be read in a review.
* `scripts/check.sh` compares the vendored copy with `dist/index.js`, so it
  has to change together with the drift check in `ci.yml`.
* Take it up again if the client goes to npm. A script tag that loads it from
  unpkg needs a published package, and new subpath exports can be added later
  without breaking anyone.

### npm publish

Not scheduled for 1.x
([#74](https://github.com/EthanY33/wirefan/issues/74), 6 h), because it needs
an npm organization that does not exist, and a published version is hard to
take back. An earlier version of this plan had it in v1.2. Until it happens
the client is installed from the repository, as its README describes. The
steps:

1. The owner creates the free `wirefan` organization on npmjs.com, which
   gives the `@wirefan` name, or picks another name if that one is taken.
2. Copy `LICENSE` into `clients/js`, add it to `files`, and add
   `publishConfig: { access: "public", provenance: true }`. Decide whether
   `examples/` goes into `files` too, because the README links to the token
   route in it. A CI step runs `npm pack --dry-run` and asserts that the
   tarball holds only `dist/`, `README.md`, `LICENSE`, `package.json` and
   what was decided about the examples.
3. `.github/workflows/release-client-js.yml` runs on `client-js-v*` tags,
   reuses the client CI job, then `npm publish --provenance` through npm
   trusted publishing (OIDC, no stored token).
4. `clients/js/CHANGELOG.md` and a versioning rule (client 0.x, independent
   of server tags).
5. The first publish is a prerelease (`0.2.0-rc.0`) under the `next`
   dist-tag. The owner publishes it by hand and then turns on trusted
   publishing for this repository in the settings of the package. As far as
   we know npm offers that setting only for a package that already exists,
   which was not checked. A version published by hand has no provenance.
6. README.md, `clients/js/README.md`, `docs/DESIGN.md` (its introduction) and
   every other place that says the client is not on npm switch to
   `npm install @wirefan/client`, and the line in README.md under "Out of
   scope for 1.x" goes.

What to know before doing it:

* The `v*` filter in `release.yml` does not match `client-js-v*`, so a client
  tag starts no server release and nothing has to be narrowed there.
* `prepare` already builds the package before it is packed, so it needs no
  `prepack` script.
* The `closed` reasons and the options settled in v1.1, so the first
  published version can start from them. If typed payloads or the smaller
  builds are wanted, they go in before it.
* The server's 1.x promise does not cover the client, so publishing it
  changes no contract.

### Publish outbox

Not scheduled ([#82](https://github.com/EthanY33/wirefan/issues/82), 5 h),
because nothing is broken: `publish()` fails with a typed error while the
client is offline, and an app that wants a queue can build one on that error
and the `resubscribed` event.

```ts
new WirefanClient({ url, key, outbox: { maxMessages: 100, maxAgeMs: 10_000 } })
```

Off by default (`maxMessages: 0`). When on and the client is connecting or
reconnecting, `publish()` queues instead of throwing. After `#resubscribeAll`
re-confirms the channel, the queue flushes FIFO at 40 messages per second,
below the server's per-connection 50/s publish budget (`docs/PROTOCOL.md`
9). Entries older than `maxAgeMs` and entries over `maxMessages` (the oldest
first) are dropped and reported on a new `dropped` event with a count.
`close()` clears the queue. The README states that this narrows, but does not
remove, at-most-once loss.

What to know before building it:

* It has to rest on publish acks. After a server restart the queues of all
  clients empty at once, against the budget that they share on their key (100
  a second by default). A message that is refused there would be lost, unless
  it stays in the queue until its `publishWithAck()` resolves. That call
  shipped in v1.1 and needs a server of that version.
* The rate per connection is a flag since v1.1 (`--conn-publish-rate`), so 40
  a second can be too fast for some servers.
* The publish limit in `web/client.js` (`PULSE_MAX`, `takeToken`) protects
  the shared demo key. It is no reconnect handling, as this plan once said.

### React hooks

Not scheduled ([#84](https://github.com/EthanY33/wirefan/issues/84), 8 h),
because it would be a second package to build, test and release on top of a
client that is not on npm, and no user has asked for it.

New package `clients/react` (`@wirefan/react`), peer dependencies `react
>=18` and `@wirefan/client`:

* `<WirefanProvider client={...}>` or `options={...}` owns the client. On
  unmount it defers `close()` to a cancellable timer so StrictMode's
  unmount-remount reuses the same client. Private channels use the
  `authorize` option of that client.
* `useWirefanState()` (`useConnectionState()` in the issue) via
  `useSyncExternalStore` over the `state` event.
* `useChannel<T>(channel, handler?, { enabled })` returns `{ lastEvent }`
  and shares one subscription across components through the client's
  existing multi-handler channel records.
* `usePublish()`.

Tests with vitest and `@testing-library/react` join the CI jobs, and the
README has a live counter as its example. Released by the same tag workflow
as the JS client, with its own tag prefix.

What to know before building it:

* StrictMode is less of a problem than this plan once said. An effect that
  creates its own client builds a new one on the second mount, and `close()`
  only ends the first. What breaks is a client created outside the effect and
  closed in its cleanup, because `close()` is final.
* Components can already share a channel: the client counts subscriptions per
  handle and leaves the channel with the last one.
* `subscribe()` rejects while the client is not connected, so `useChannel`
  has to wait for the connection.

### Go client

Not scheduled ([#85](https://github.com/EthanY33/wirefan/issues/85), 14 h),
because it is a module of its own with versions, a CI job and reconnect logic
to maintain, and nothing waits for it. `wirefan tail` and `wirefan publish`
shipped with a small helper instead ([06-cli-examples.md](06-cli-examples.md)).

Separate module `clients/go` (`github.com/EthanY33/wirefan/clients/go`,
its own `go.mod`), so it is versioned independently and does not widen the
server's 1.x promise. Built on `github.com/coder/websocket`.

```go
c, err := wirefan.Dial(ctx, "wss://host/v1/connect", keyID,
    wirefan.WithAuthorize(func(ctx context.Context, socketID, channel string) (string, error) { ... }),
    wirefan.WithReconnect(wirefan.DefaultReconnect))
sub, err := c.Subscribe(ctx, "room-1", func(ev wirefan.Event) { ... })
err = c.Publish(ctx, "room-1", map[string]any{"msg": "hi"})
```

Reconnect defaults mirror the JS client (300 ms doubling to 15 s, jitter
0.25), resubscribe uses fresh tokens, errors are `*wirefan.Error{Code, Op,
Channel}`, final answers match the JS behavior above, and `Close`
honors context. Tests run against an in-process server through a `replace`
directive in the test module; a new CI job runs `go test -race` in
`clients/go`. `cmd/loadtest` moves to it only if the benchmark numbers do
not change. `clients/go/README.md` documents the reconnect and error
semantics and is linked from the main README, and the package has an example
that runs as a test.

What to know before building it: the protocol is plain JSON, so any Go
WebSocket library can speak it today.

## Protocol and API changes

| Where | Change | Status |
| ----- | ------ | ------ |
| `@wirefan/client` | `closed` reasons `key-revoked` and `auth-failed`, `hint` on `reconnecting`, options `fetch` and `eventTarget`, `publishWithAck` (from [02-protocol-api.md](02-protocol-api.md)) | v1.1 |
| Server | `Access-Control-Allow-Origin: *` on refusals of `/v1/connect` | v1.1 |
| `@wirefan/client` | `./server` export | left out |
| `@wirefan/client` | Generic `Channels` parameter, `parse` hook, `./min` and `./global` exports, `outbox` option, `dropped` event | not scheduled |
| `@wirefan/react` | New package | not scheduled |
| `github.com/EthanY33/wirefan/clients/go` | New module | not scheduled |

## Compatibility impact

`docs/COMPATIBILITY.md` excludes the JS client API from the server promise;
it is 0.x and may change in a minor. Even so, the changes in v1.1 are
additive except the widened `closed.reason` union, which a TypeScript
`switch` with an exhaustive check would notice; the CHANGELOG calls it out.

The client speaks wire protocol v1 and works with every 1.x server, with two
limits. `publishWithAck()` needs a server newer than 1.0.2. A server up to
1.0.2 also answers `401 invalid key` while it cannot read its key store, and
that ends the client although the key is valid. So upgrade the server first,
or pass `fetch: false`.

## Task breakdown

| Order | Issue | Est. | Status |
| ----- | ----- | ---- | ------ |
| 1 | [#71](https://github.com/EthanY33/wirefan/issues/71) Final answers | 6 h | v1.1 |
| 2 | [#72](https://github.com/EthanY33/wirefan/issues/72) Typed payloads | 5 h | not scheduled |
| 3 | [#73](https://github.com/EthanY33/wirefan/issues/73) Bundle | 4 h | not scheduled |
| 4 | [#74](https://github.com/EthanY33/wirefan/issues/74) npm publish | 6 h | not scheduled |
| 5 | [#81](https://github.com/EthanY33/wirefan/issues/81) Network-aware reconnect | 4 h | v1.1 |
| 6 | [#82](https://github.com/EthanY33/wirefan/issues/82) Publish outbox | 5 h | not scheduled |
| 7 | [#83](https://github.com/EthanY33/wirefan/issues/83) Token route | 5 h | v1.1 |
| 8 | [#84](https://github.com/EthanY33/wirefan/issues/84) React hooks | 8 h | not scheduled |
| 9 | [#85](https://github.com/EthanY33/wirefan/issues/85) Go client | 14 h | not scheduled |

Issues 2 and 3 would land before 4 so the first published package already
has its final exports. Issue 8 builds on 2 and 4.

Every change to `clients/js/src` regenerates `web/wirefan-client.js`. Run
`npm run vendor:web` in `clients/js`, and never merge that file by hand.

## Test plan

Shipped with v1.1, in `clients/js/test`:

* Final answers: `reconnect.test.ts` with a fake socket and a fake `fetch`;
  `integration.test.ts` revokes a key through the admin API, and the client
  closes with `key-revoked` and makes no further dial.
* Network events: `reconnect.test.ts` with a fake event target. Repeated
  events inside the 1 s floor produce one dial, and `close()` removes every
  listener.
* Token route: `token-route.test.ts`, and `integration.test.ts` for a
  private channel on the real server.
* Demo page: `demo-page.test.ts` ([08-testing.md](08-testing.md)).

For the items that are not scheduled:

* Outbox: three publishes during a reconnect arrive in order after
  resubscribe (real server); overflow and stale entries are dropped and
  counted; a 200-message flush never triggers `RATE_LIMITED_CONN`; with the
  outbox off nothing changes.
* Types: `expectTypeOf` tests, among them that `ServerFrame` still narrows
  and that `WirefanErrorCode` still accepts unknown strings; untyped usage
  compiles as before; `dist/index.d.ts` keeps every existing export.
* Bundle: the IIFE build works from a plain script tag in the demo smoke
  page; the size gate runs in CI; existing ESM users see no change.
* npm: `npm pack --dry-run` content check; a server `v*` tag does not
  trigger the client workflow and the reverse; `npm view @wirefan/client`
  resolves after the first publish.
* React: under StrictMode exactly one WebSocket and one subscribe frame;
  two components on one channel share one subscription and both get its
  events; last unmount unsubscribes; provider unmount closes once; type tests
  show that `useChannel<T>` yields typed events.
* Go: the package example connects, subscribes and receives what another
  client publishes; killing and restarting the server reconnects and
  resubscribes; private channel works through `WithAuthorize` across a
  reconnect; `go test -race` passes in CI.

## Known gaps

In the client:

* An answer that arrives after `ackTimeoutMs` (10 s) is taken for the answer
  to the next subscribe on that channel. If the server refuses that one for
  the moment, its handle is active but gets nothing until the next reconnect.
  Subscribe acks carry no request id in v1, so there is no simple fix.
* When a channel's resubscribe was refused for the moment and a new
  `subscribe()` to it is then refused for good, the older handles go inactive
  without the `error` event that the README promises.
* If an app leaves a channel and subscribes again before a resubscribe is
  answered, a refusal of that resubscribe still fires `error`, although the
  new subscription is live.

On the demo page:

* On phones up to 360 px wide the "Open a second tab" button is too narrow for
  its label.
* A page that was live and is then kept out by the connection cap says so only
  after it has given up. Until then it reads "Connection lost".
* If the server becomes unreachable while the cap keeps a page out, the page
  goes on naming the cap.
* With a key that may only listen, the page says that a pulse "went to the
  server and back" although the server refused it.

## Open questions

* Should the outbox drop messages queued for a channel whose resubscribe
  fails definitively, and report them on `dropped`? Proposed: yes.
* Go client: expose a channel-of-events API in addition to callbacks?
  Proposed: callbacks only at first, matching the JS client.
* Should `@wirefan/react` wait for the JS client's own 1.0 before its first
  publish? Proposed: publish as 0.x alongside the client.
