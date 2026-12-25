# @wirefan/client

JavaScript/TypeScript client for the [wirefan](https://github.com/EthanY33/wirefan) WebSocket fan-out server. Zero runtime dependencies. Runs in browsers and on Node 22 or later out of the box. Node 22+ is required (`engines` is `>=22`; 22 is the first line with a global `WebSocket` enabled by default). A custom WebSocket implementation can be injected for tests or other runtimes (see [Node / injection](#node--injection)).

Not yet published to npm. Install from the repo:

```sh
cd clients/js && npm install && npm run build
# then depend on it locally, e.g.
npm install /path/to/wirefan/clients/js
```

## Compatibility

- Speaks wire protocol `v1` ([docs/PROTOCOL.md](../../docs/PROTOCOL.md)) and works with wirefan server 1.x.
- The client API itself is 0.x (currently 0.1.0): it may change in minor versions until it reaches 1.0.
- Requires Node 22+ outside the browser; see [Node / injection](#node--injection).

## Quickstart

```js
import { WirefanClient } from "@wirefan/client";

const client = new WirefanClient({
  url: "wss://relay.example.com",   // path defaults to /v1/connect
  key: "01...",                    // API key id from POST /v1/keys
});

await client.connect();
const sub = await client.subscribe("demo", (ev) => {
  console.log(ev.channel, ev.data, ev.id);
});
client.publish("demo", { hello: "world" });
// later:
await sub.unsubscribe();
client.close();
```

## Reconnect semantics (read this)

- On any unexpected disconnect the client retries with exponential backoff plus jitter: delays start at 300 ms, double each attempt, cap at 15 s, and each is scaled by a random factor in [0.75, 1.25]. All parameters are settable via the `reconnect` option.
- In a browser the client does not wait out a long delay when the network may be back. An `online` event, a tab that becomes visible again and a page that returns from the back/forward cache each move the next attempt up to the first backoff step (about 300 ms), though never to within a second of the last dial. They also start the backoff and the count toward `maxAttempts` over, so that a client that had nearly given up does not do so just as the network returns. `reconnecting` then fires again with `attempt` 1 and the new `delayMs`. An event that comes during a dial counts once that dial has failed. The next dial then follows after the first backoff step, even if the failed one started less than a second before. The client hears these events on `globalThis`. Pass another event target as the `eventTarget` option, or `false` to turn this off. Node has no such events, so nothing changes there.
- `reconnect: false` makes the client single-use: the first unexpected disconnect emits `closed` with reason `"exhausted"` (no attempts are made), or `"key-revoked"` when the server closed the connection because the key was revoked, and permanently closes the client; any later `connect()` rejects with `client is closed; create a new WirefanClient`.
- Each dial is bounded by `handshakeTimeoutMs` (default 10 s), covering the upgrade plus the wait for the server's `connected` frame. A connection that upgrades but never becomes ready is torn down and fed to the same backoff path.
- After a reconnect the client automatically resubscribes every channel you were on and then emits `resubscribed`. Your handlers stay attached; you do nothing. The channels are restored side by side, so a slow `authorize()` for one channel does not hold up the others; `resubscribed` follows once every channel's first attempt has settled.
- A resubscribe that fails does not silently cost you the channel. What happens depends on the failure:
  - The connection drops again mid-restore: the channel is kept and the next connection restores it (no `error` event; `disconnected` already told you).
  - A transient failure (the ack times out, the server answers `RATE_LIMITED` or `RATE_LIMITED_CONN` because a reconnect herd hit its rate limit, the server answers `SUBSCRIBE_FAILED` because the subscribe lost a race with its channel cleanup, your `authorize()` throws or does not settle within `authorizeTimeoutMs`, or a code this client does not know): the client emits `error`, keeps the channel, and retries on the same connection with the reconnect backoff curve. Once a retry lands, the channel gets its own `resubscribed` event. Retries stop when the connection drops (the next connection starts over), when you unsubscribe, or on `close()`.
  - A definitive refusal (`AUTH_FAILED`, `AUTH_REPLAYED`, `RESERVED_CHANNEL`, `FORBIDDEN_SCOPE`, `BAD_CHANNEL`, any `LIMIT_*` code): the client emits `error` and drops the channel; its handlers stop and its `Subscription.active` turns false for good (subscribing again returns a new handle).
- The server issues a fresh `socket_id` per connection and subscribe tokens are single-use and socket-bound, so the client re-invokes your `authorize` callback for every `private-`/`presence-` resubscribe. Never cache tokens. This holds even when the drop lands while an `authorize()` call is still in flight: the stale attempt is abandoned (a connection-epoch check stops its token from ever reaching the new socket) and the resubscribe fetches a fresh token bound to the new `socket_id`.
- If that interrupted attempt was your own `subscribe()` call and the client has reconnected by the time it fails, the call adopts the resubscribe instead of rejecting: it resolves with your handler attached once the channel is confirmed on the new connection, or rejects with the refusal if the server turns it down (the same error the `error` event reports, even when the refusal lands before the interrupted attempt fails). It rejects with `ConnectionClosedError` only when the client is not connected again yet, and then your handler is removed.
- An explicit `close()` never reconnects and is terminal: construct a new client to connect again.
- If `reconnect.maxAttempts` consecutive attempts fail, the client emits `closed` with reason `"exhausted"` and stops. The client is then permanently closed, exactly as with `reconnect: false` above. The count starts over with every connection, and with each of the browser events above.
- A key that the server no longer accepts ends the client for good too, because no retry can fix that:
  - The key is revoked while the client is connected (close `1008`, reason `key revoked`): `disconnected` with `willReconnect: false`, then `closed` with reason `"key-revoked"`.
  - The server refuses the key when the client dials (`401 invalid key`): `closed` with reason `"auth-failed"`. The client finds this out only after its second failed dial in a row (see below). With `reconnect: false` it has given up by then, and with a `maxAttempts` of 1 or 2 it may have; it then closes with `"exhausted"` instead.

  Either way a pending `connect()` rejects with `ConnectionClosedError`, and you need a new client with a valid key. A `1008` with another reason, such as `slow consumer`, is retried like any other disconnect.
- A refused WebSocket does not say why, so the client asks. From the second failed dial in a row on, it also sends a plain `GET` to the http(s) form of the connect URL and reads the answer ([docs/PROTOCOL.md](../../docs/PROTOCOL.md) section 3.2), while the retries go on. Only `401 invalid key` ends the client. `429` and `503 draining` put a `hint` on the `reconnecting` events that follow: `"ip-cap"` (too many connections from this address) or `"draining"` (the server is shutting down). After any other answer, or none, the client just keeps retrying.
- That request goes through the global `fetch`. Pass your own function as the `fetch` option, or `false` to send no request at all; the client then retries a refused key until its attempts run out. With an injected `webSocket` it is off unless you pass `fetch` as well. If the page has a Content-Security-Policy, its `connect-src` must allow the `https://` form of the server's address next to the `wss://` one, or the browser blocks the request and the client keeps retrying. On a page from another origin than the server it needs a wirefan newer than 1.0.2: a browser does not show the page the answer of an older one, so there the client keeps retrying. In Node and on a page from the server's own origin the client does read the answer, and a wirefan up to 1.0.2 also says `401 invalid key` while it cannot read its key database. The client then ends with `"auth-failed"` although the key is valid, so upgrade the server before the client, or pass `fetch: false`.
- Keepalive: the server pings every 30 s and disconnects a peer that does not answer a ping within 10 s. Browsers and Node answer pings automatically (below the JavaScript API), so a healthy idle connection stays up with no work on your part and no application-level heartbeat. If the connection does die (proxy timeout, network change, a peer that stopped answering), the close event triggers the reconnect path above.
- Delivery is at-most-once and only per-subscriber FIFO is guaranteed. A reconnect window loses whatever was published while you were away; there is no replay.

## Private and presence channels

Subscribing to `private-*` or `presence-*` requires a token. Your app server gets it from wirefan's `POST /v1/auth/sign` after checking that the user may join the channel, and the client fetches it from your app server through a callback.

For the app server, copy [`examples/token-route.mjs`](examples/token-route.mjs), a route with no dependencies. It belongs there because it holds the API key secret, which must never reach the browser. In a Next.js app it becomes a route handler like this:

```js
// app/wirefan/token/route.js
import { tokenRoute } from "./token-route.mjs";

export const POST = tokenRoute({
  url: "https://relay.example.com",
  keyId: process.env.WIREFAN_KEY_ID, // the browser can connect with another key
  keySecret: process.env.WIREFAN_KEY_SECRET,
  canJoin: async (request, channel) => {
    const user = await currentUser(request); // your own login check
    return user ? channel === `private-user-${user.id}` : false;
  },
});
```

`canJoin` is your access check. Only `true` lets the user in, who can then read the channel, and publish on it unless the browser's key may only listen. For anything else the route answers `403` without asking wirefan. When wirefan gives it no token it answers `502`, with wirefan's status in the body. The same route runs anywhere a route takes a `Request` and returns a `Response`, for example on Bun, Deno or Cloudflare Workers. Express passes `req` and `res` instead, so there, after `express.json()`, call it with `new Request("http://localhost", { method: "POST", headers: req.headers, body: JSON.stringify(req.body) })` and copy the status, headers and body of its answer to `res`.

In the browser, give the client a callback that calls the route:

```js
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
```

Return an empty string only when the user may not join, since it makes the client drop the channel; throw on any other failure, which counts as temporary, so that `subscribe()` rejects with your error and a resubscribe after a reconnect is retried.

The callback runs once per subscribe attempt, including automatic resubscribes. Each call has `authorizeTimeoutMs` to settle (default: the value of `ackTimeoutMs`, 10 s). Past that the attempt fails with `AuthorizeTimeoutError`: your `subscribe()` call rejects with it, a resubscribe after a reconnect reports it on `error` and retries, and a token that arrives late is discarded. Raise the option if your token endpoint can legitimately take longer.

## Confirmed publishes

`publish()` returns as soon as the message is on its way. If you need to know what became of it, `publishWithAck()` waits for the server's answer and resolves with the id of the event, which subscribers see as `ev.id`:

```js
const id = await client.publishWithAck("demo", { hello: "world" });
```

What each outcome means:

- It resolves: the server accepted the message and handed it on. That does not mean that anyone received it, because delivery is still at-most-once.
- It rejects with a `WirefanError`: the message was not published. `.code` says why, for example `RATE_LIMITED_CONN` or `NOT_SUBSCRIBED`. Each call gets its own answer, however many are waiting on one channel, and the refusal does not also go to the `error` event.
- It rejects with `AckTimeoutError` (after `ackTimeoutMs`, default 10 s), or with `ConnectionClosedError` because the connection ended while the call was waiting: nobody knows whether the message was published. Publishing it again can deliver it twice, so put an id of your own in the data if that matters.
- It rejects at once with `ConnectionClosedError` because the client is not connected: nothing was sent.

The server has to be newer than 1.0.2. An older one publishes the message but never answers, so there every call times out.

## Publishing from your server

Your server does not need this client to publish. One HTTP request does it, with the id and the secret of an API key:

```js
const res = await fetch("https://relay.example.com/v1/publish", {
  method: "POST",
  headers: { Authorization: `Bearer 01...:${process.env.WIREFAN_KEY_SECRET}` }, // 01... is the key id
  body: JSON.stringify({ channel: "private-user-42", data: { hello: "world" } }),
});
if (!res.ok) throw new Error(`not published: HTTP ${res.status} ${await res.text()}`);
const { id } = await res.json(); // the id that subscribers see as ev.id
```

This works on every channel, also on `private-` and `presence-` ones, without a token and without subscribing. Do it only on your server, because the secret must never reach the browser. A `429` means that the API key is over its rate limit, which it shares with every client that connects with the same id; wait for the number of seconds in `Retry-After` and send it again. [docs/PROTOCOL.md](../../docs/PROTOCOL.md) section 13.1 has all the answers. The server has to be newer than 1.0.2.

If only your server publishes, connect the browser with another key that may only listen. Everybody can read the key id in a page, and with the id of a key that has full access they can publish too. [docs/DEPLOY.md](../../docs/DEPLOY.md) section 6 ("A key that can only listen") has the steps. On such a key `publish()` gets `FORBIDDEN_SCOPE` on the `error` event, and `publishWithAck()` rejects with it.

## Events

```js
client.on("connected",    ({ socketId, reconnected }) => {}); // reconnected is false for the first successful connection
client.on("disconnected", ({ code, reason, willReconnect }) => {});
client.on("reconnecting", ({ attempt, delayMs, hint }) => {}); // hint: "ip-cap" | "draining" | undefined
client.on("resubscribed", ({ channels }) => {}); // after the restore pass, then once per channel a retry restored
client.on("state",        ({ state, previous }) => {}); // idle|connecting|connected|reconnecting|closed
client.on("error",        (err) => {});  // server errors not tied to an in-flight call, and resubscribe failures
client.on("closed",       ({ reason }) => {}); // "explicit" | "exhausted" | "key-revoked" | "auth-failed"
```

Every `on()` returns an unsubscribe function. `reconnected` stays false on the first successful connection even when earlier dials failed; it is true only after a connection that had been up drops and comes back.

## Errors

Failures are typed: `WirefanError` (a server `error` frame; `.code` carries the server's code, e.g. `AUTH_FAILED`, `RATE_LIMITED`, `RESERVED_CHANNEL`), `ConnectionClosedError`, `AckTimeoutError`, `AuthorizeTimeoutError`, `ConfigurationError`. `subscribe()` rejects with the matching `WirefanError` when the server refuses, and so do `Subscription.unsubscribe()` and `publishWithAck()`; a refused `publish()` surfaces on the `error` event.

Error routing depends on the server:

- Servers that name the frame an error answers (the optional `op` and `channel` fields on `error` frames) are routed exactly: the error settles the pending `subscribe` or `unsubscribe` for that channel, or the `publishWithAck()` call it belongs to, and anything else (a refused `publish()`, or an operation that is no longer pending) goes to the `error` event. `WirefanError.op` and `WirefanError.channel` carry those fields, so you can tell on which channel a `publish()` was refused, but not which one if several were on their way there; use `publishWithAck()` for that. Channel names longer than 128 UTF-8 bytes are refused before anything is sent: `subscribe()` and `publishWithAck()` reject and `publish()` throws a `WirefanError` with code `BAD_CHANNEL`, because the server leaves such names out of its error frames.
- Older servers send neither field. The client then falls back to attributing subscribe-class codes to the oldest in-flight subscribe; with many concurrent subscribes racing publishes, that attribution is heuristic (see `SUBSCRIBE_ERROR_CODES` in `src/index.ts`), and an unsubscribe the server refuses waits for its ack timeout.

Two consequences worth knowing:

- An unsubscribe the server refuses (for example `RATE_LIMITED`) rejects, but the client has already forgotten the channel, so events that still arrive for it are dropped until the connection ends.
- A subscribe that timed out (`AckTimeoutError`) is forgotten locally. If its ack arrives late, the client sends an unsubscribe so the server does not keep a subscription nobody holds.

## Node / injection

Node 22+ is required and enables the global `WebSocket` by default; nothing to configure there. For tests, a custom transport, or another runtime without a usable global `WebSocket`, inject an implementation:

```js
import WebSocket from "ws";
const client = new WirefanClient({ url, key, webSocket: WebSocket });
```

Pass `fetch` next to it if the client should still ask why the server refuses it (see [Reconnect semantics](#reconnect-semantics-read-this)).

## Tests

```sh
npm test
```

This type-checks `src` and `test` first, then runs the tests. Unit tests run against a scripted in-memory fake WebSocket (deterministic reconnect/backoff coverage). The integration suite boots the real Go server and is skipped, with a visible notice, unless a `wirefan` binary exists at the repo root (or `WIREFAN_BIN` points to one):

```sh
go build -o wirefan.exe ./cmd/wirefan   # repo root
cd clients/js && npm test
```

A `WIREFAN_BIN` that names a missing file is an error. npm runs the tests in `clients/js`, so give it a full path.
