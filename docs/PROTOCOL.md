# wirefan wire protocol v1

## 1. Overview

wirefan is a single-binary Go WebSocket fan-out server. Clients subscribe
to named channels over WebSocket, and a JSON event published to a channel
is delivered to every subscriber on it. This document specifies the v1
wire protocol as wirefan implements it: the JSON message shapes, the HTTP
handshake, the auth flow, the error and close codes, and the limits.
[`COMPATIBILITY.md`](COMPATIBILITY.md) says which parts of it the 1.x
releases promise to keep.

**Protocol identifier:** `v1`. The string `"version": "v1"` is sent in
the first server frame on every successful connection (see §5.2).

## 2. Transport

| Layer        | Choice                                                           |
| ------------ | ---------------------------------------------------------------- |
| Transport    | WebSocket (RFC 6455). wirefan serves plain HTTP; `wss://` comes from a TLS-terminating proxy in front of it (see [`DEPLOY.md`](DEPLOY.md)). |
| WS library   | `github.com/coder/websocket` (server side)                       |
| Subprotocol  | None. Clients SHOULD NOT request a `Sec-WebSocket-Protocol`.     |
| Message type | Text only. The server sends text messages; clients MUST do the same. A binary data frame is answered with `BAD_FRAME` (§7) and is not processed; the connection stays open. |
| Encoding     | UTF-8 JSON. One JSON object per WebSocket message.               |
| Compression  | Not negotiated.                                                  |

A single WebSocket connection is bidirectional and full-duplex; client
and server frames share the same stream. In this document a protocol
frame, such as a `subscribe` frame, is one JSON object sent as one
WebSocket text message; close, ping and pong frames are WebSocket control
frames.

## 3. Connection establishment

### 3.1 Endpoint

```
GET /v1/connect?key=<API_KEY_ID>
Upgrade: websocket
Connection: Upgrade
```

`<API_KEY_ID>` is the `id` returned by `POST /v1/keys`. The secret is
**not** sent on this endpoint; secrets are only used by app servers
calling `/v1/auth/sign` and `/v1/publish`.

### 3.2 Pre-upgrade rejection codes

Before accepting the upgrade the server runs these checks in order and
answers the first one that fails with a plain-text HTTP response:

| Order | HTTP          | Reason                                                   |
| ----- | ------------- | -------------------------------------------------------- |
| 0     | 503           | The server is shutting down (`draining`). Reconnect with backoff; another instance or the restarted process will accept. |
| 1     | 401, 503      | 401 when the `key` query param is missing (`missing key`), or the key is unknown or revoked (`invalid key`). 503 when the key store could not be read (`key store unavailable`): the key was not judged, so retry with backoff. |
| 2     | 429           | Per-source-IP active-connection cap reached (default 200, `WIREFAN_IP_CAP`). |
| 3     | 426, 405, 400 | WebSocket handshake rejected by `coder/websocket`: 426 when the request is older than HTTP/1.1 or its `Connection` and `Upgrade` headers do not ask for a WebSocket upgrade; 405 when the method is not `GET`; 400 when `Sec-WebSocket-Version` is not `13` or `Sec-WebSocket-Key` is missing, repeated or malformed. |
| 4     | 403           | `Origin` not allowed by `--allowed-origins`. A request without an `Origin` header, or whose `Origin` host equals its `Host`, passes this check. |

Because the key is checked first, a plain GET without upgrade headers
gets 401 rather than 426 when its key is missing or invalid.

A browser does not tell a page why its WebSocket was refused, but the page
can send the same request as a plain GET and read the answer. The 401, 429
and 503 replies in this table carry `Access-Control-Allow-Origin: *`, so
that also works for a page on another origin. The replies of checks 3 and
4 do not. `invalid key` is final for that key; retry after any other
answer, with backoff. Servers up to 1.0.2 also answer `invalid key` while
they cannot read the key store, so from those it is not always final.

For the 429 check the source IP is the TCP peer address or, when the peer
is listed in `WIREFAN_TRUSTED_PROXIES`, the rightmost `X-Forwarded-For`
hop not in that list. Repeated `X-Forwarded-For` header lines are read as
one list, in the order received. IPv4 clients are counted per address and
IPv6 clients per /64 prefix; an IPv4-mapped IPv6 address counts as its
IPv4 address.

### 3.3 First server frame

Immediately after the upgrade the server sends a `connected` frame
(see §5.2). The client MUST treat the connection as not-yet-ready
until it has received this frame. The one exception: if the API key is
revoked while the upgrade is in progress, the server closes the
connection with 1008 `key revoked` instead of sending `connected` (§8).
Likewise, a connection whose upgrade completes just as shutdown begins is
closed with 1001 `shutdown` before `connected`.

## 4. Auth flow

`public-*` (and any non-`private-`, non-`presence-`,
non-`_`-prefixed) channel names require no token. `private-*` and
`presence-*` channels require an HMAC token that is **bound to the
issuing socket_id** and to one channel, so a token leaked to a third
party cannot be used on a different connection or for a different
channel.

wirefan signs every token itself, with a signing secret it generates at
startup and holds only in memory. The app server never sees that secret.
It holds an API key secret, which it uses to ask wirefan for a token after
running its own access check. Before any of this, the operator creates the
API key with `POST /v1/keys` (§13), gives the key `id` to the browser app
and keeps the key `secret` in the app server's configuration. These can also
belong to two keys, because a token works on a connection opened with any key.
The browser can then have a key that may only listen (§13.2).

```
 Browser                 App server                  wirefan
    |                         |                         |
    | GET /v1/connect?key=<id>|                         |
    |-------------------------------------------------->|
    |                         | connected, socket_id S  |
    |<--------------------------------------------------|
    | may I join private-x?   |                         |
    | (socket_id S)           |                         |
    |------------------------>|                         |
    |                         | your own login check    |
    |                         |                         |
    |                         | POST /v1/auth/sign      |
    |                         | Bearer <id>:<secret>    |
    |                         | {socket_id S, channel}  |
    |                         |------------------------>|
    |                         |                         | signs T with its
    |                         |                         | per-boot secret
    |                         | 200 {"token": T}        |
    |                         |<------------------------|
    | token T                 |                         |
    |<------------------------|                         |
    | subscribe, channel private-x, token T             |
    |-------------------------------------------------->|
    |                         | subscribed, private-x   |
    |<--------------------------------------------------|
```

`POST /v1/auth/sign` is on the public listener. It takes
`Authorization: Bearer <id>:<secret>`; the `Bearer ` prefix (exactly that
case and one space) is optional, and a bare `<id>:<secret>` is accepted
too. For some time after a key got a new secret, its old one is accepted as
well (§13.3). The body is `{"socket_id": "...", "channel": "..."}`. The
handler answers:

| HTTP | Body                                            | When                                   |
| ---- | ----------------------------------------------- | -------------------------------------- |
| 401  | `bad credentials`                               | The credentials are missing or contain no `:`, the key is unknown or revoked, or the secret is wrong. Checked before the body is read, and again once it has arrived. |
| 503  | `key store unavailable`                         | The key store could not be read, so the credentials were not checked. Retry with backoff. |
| 400  | `bad request`                                   | The body does not decode as that JSON object. |
| 400  | `bad request: socket_id is not a valid socket id` | `socket_id` is not a ULID (26 Crockford base32 characters), the only shape `/v1/connect` issues. |
| 400  | `bad request: channel must be a valid private- or presence- channel name` | `channel` is empty, over 128 bytes, contains a C0 control character or DEL, or does not start with `private-` or `presence-`. Public channels and `_wirefan-stats` need no token, so none is minted for them. |
| 403  | `this API key may not use this channel`         | The key is limited to other channels (§13.2). A key that may not publish can still sign, because a token only lets a connection subscribe. |
| 200  | `{"token": "..."}`                              | Otherwise.                             |

The server does not check that `socket_id` belongs to an open connection,
or to one opened with the same API key: the token is bound only to the
`socket_id`, the channel and its expiry.

Token TTL is **5 minutes** from issuance (`auth.SignToken`, called by
the sign handler in `internal/server/rest.go`). Tokens are also
**single-use**: each carries a random `jti` that the server records on
first successful verify. A token is spent as soon as it verifies, even if
the subscribe then fails with `LIMIT_CHANNELS`, `LIMIT_SUBSCRIBERS` or
`SUBSCRIBE_FAILED`; a retry needs a fresh token. Presenting a spent,
unexpired token again on the same connection for the same channel, after
that subscribe failed or after the channel was unsubscribed, gets
`AUTH_REPLAYED`. On any other connection it fails the `socket_id` binding
and gets `AUTH_FAILED`, because the signature is checked before the
replay cache (§5.10). Re-subscribing to a channel the connection still
holds is acked without looking at the token (§5.4). Reconnects get a new
`socket_id` and therefore must obtain a new token. A server restart
generates a new signing secret, so every token issued before it stops
verifying.

## 5. Message shapes

All frames are JSON objects with a required `type` field. Fields not
listed below MUST be ignored by both sides (forward-compatibility). The
order of fields within an object is not significant.

### 5.1 Direction summary

| Type          | Direction       | Closes conn on failure? |
| ------------- | --------------- | ----------------------- |
| `connected`   | Server → Client | n/a                     |
| `subscribed`  | Server → Client | n/a                     |
| `unsubscribed`| Server → Client | n/a                     |
| `event`       | Server → Client | n/a                     |
| `published`   | Server → Client | n/a                     |
| `error`       | Server → Client | No                      |
| `subscribe`   | Client → Server | No                      |
| `unsubscribe` | Client → Server | No                      |
| `publish`     | Client → Server | No                      |

### 5.2 `connected` (Server → Client)

Sent once, immediately after upgrade.

```json
{
  "type": "connected",
  "socket_id": "01HKQ8M5YVF3T6X9N2Q1ZRWBP4",
  "version": "v1"
}
```

| Field       | Type   | Notes                                            |
| ----------- | ------ | ------------------------------------------------ |
| `socket_id` | string | ULID (Crockford base32, 26 chars). Per-connection. |
| `version`   | string | Protocol version. Currently `"v1"`.              |

### 5.3 `subscribe` (Client → Server)

```json
{
  "type": "subscribe",
  "channel": "private-room42",
  "token": "1714932000000:9f8a...c41d:VXNl...c2lnbg"
}
```

| Field     | Type   | Required when                       |
| --------- | ------ | ----------------------------------- |
| `channel` | string | always                              |
| `token`   | string | only when `channel` starts with `private-` or `presence-` and the connection does not already hold it; ignored otherwise |

### 5.4 `subscribed` (Server → Client)

Acknowledges an accepted subscribe.

```json
{ "type": "subscribed", "channel": "private-room42" }
```

Subscribing to a channel the connection already holds returns
`subscribed` again without duplicate state, and without requiring,
verifying or consuming a token. The repeated subscribe still goes through
the channel-name, reserved-name and rate-limit checks (§7, §9).

### 5.5 `unsubscribe` (Client → Server)

```json
{ "type": "unsubscribe", "channel": "private-room42" }
```

### 5.6 `unsubscribed` (Server → Client)

Acknowledges an unsubscribe, whether or not the client was subscribed
(idempotent). An unsubscribe refused with `BAD_CHANNEL`,
`RATE_LIMITED_CONN` or `RATE_LIMITED` gets that `error` frame instead.

```json
{ "type": "unsubscribed", "channel": "private-room42" }
```

### 5.7 `publish` (Client → Server)

```json
{
  "type": "publish",
  "channel": "private-room42",
  "data": { "msg": "hello", "from": "alice" },
  "ref": "p-17"
}
```

| Field     | Type      | Notes                                        |
| --------- | --------- | -------------------------------------------- |
| `channel` | string    | The publisher MUST be subscribed first (`NOT_SUBSCRIBED` otherwise). |
| `data`    | any JSON  | Delivered to subscribers as `event.data` (§5.8). If absent, subscribers receive `null`. |
| `ref`     | string    | Optional. Asks the server to confirm this publish. 1 to 64 bytes, without C0 control characters or DEL (U+007F). Any other value is treated as if the field were absent. |

A refused publish gets an `error` frame with `"op": "publish"`. A
successful one is not acknowledged unless it has a `ref`. Because a
publisher must be subscribed to the channel, it receives its own `event`
like every other subscriber (the server does no echo suppression).

A successful publish with a `ref` is confirmed to the publisher, and to
nobody else, with this frame:

```json
{
  "type": "published",
  "channel": "private-room42",
  "ref": "p-17",
  "id": "01HKQ8M9F7XPQVJZ4YCZ7G3W2A"
}
```

| Field     | Type      | Notes                                        |
| --------- | --------- | -------------------------------------------- |
| `channel` | string    | The channel of the publish.                  |
| `ref`     | string    | The `ref` of the publish.                    |
| `id`      | string    | The `id` of its `event`, the same for every subscriber (§5.8). |

A refused one gets its `error` frame with the same `ref` (§5.9). The server
only repeats a `ref`, so a client that has several publishes on the way
should give each its own.

* `published` means that the server accepted the publish and handed the
  event on. It does not say that any subscriber received it (§10).
* It can arrive before or after the publisher's own `event`.
* The answer is lost if the connection ends first or the send buffer is full
  (§11), and a server up to 1.0.2 ignores `ref`. A client therefore needs a
  timeout, after which it does not know whether the event went out.
  Publishing it again can deliver it twice. If that matters, put an id of
  your own in `data`.

An app server can publish without a WebSocket, and without subscribing,
with `POST /v1/publish` (§13.1).

### 5.8 `event` (Server → Client)

Delivered to every subscriber of `channel`.

```json
{
  "type": "event",
  "channel": "private-room42",
  "data": { "msg": "hello", "from": "alice" },
  "id": "01HKQ8M9F7XPQVJZ4YCZ7G3W2A"
}
```

| Field     | Type      | Notes                                        |
| --------- | --------- | -------------------------------------------- |
| `id`      | string    | Server-assigned ULID, one per `event`. Events on `_wirefan-stats` carry a ULID too. |
| `data`    | any JSON  | The publisher's `data` as the same JSON value, re-encoded compactly (see below). |

The server re-encodes `data` before fanning it out: whitespace between
JSON tokens is removed and everything else, including escape sequences
inside strings, passes through unchanged. `<`, `>` and `&` are not
rewritten as `\u00XX` escapes, so an event is about as large as the
publish that produced it. An absent `data` field is sent as `null`.

### 5.9 `error` (Server → Client)

```json
{
  "type": "error",
  "code": "AUTH_FAILED",
  "message": "invalid token",
  "op": "subscribe",
  "channel": "private-room42"
}
```

| Field     | Type   | Notes                                              |
| --------- | ------ | -------------------------------------------------- |
| `code`    | string | Machine-readable code, listed in §7.               |
| `message` | string | Human-readable text. Match on `code`, not on this. |
| `op`      | string | Optional. `"subscribe"`, `"unsubscribe"` or `"publish"` when the error answers a client frame of that type. Every error answering such a frame carries it; `BAD_JSON`, `BAD_TYPE` and `BAD_FRAME` do not. |
| `channel` | string | Optional. The channel exactly as the client sent it in that frame. Omitted when the frame had no (or an empty) channel, and when the channel is longer than 128 bytes, since such a name cannot be a real channel. `op` is still present in both cases. |
| `ref`     | string | Optional. The `ref` of the publish that the error answers, if it had one (§5.7). |

`op` and `channel` let a client match an error to the request that caused
it. Only a `ref` tells two publishes to the same channel apart. The
connection is **not** closed; the client may retry or take corrective
action.

### 5.10 Token format

Clients MUST treat the subscribe token as an opaque string. Only wirefan
produces and reads it, and its layout may change in any release. What
follows describes the current layout for reference.

`SignToken` in `internal/auth/token.go` produces a three-part value:

```
<expiry_unix_ms>:<jti>:<base64url_no_padding(mac)>

mac = HMAC_SHA256(signing_secret,
        "v1|<expiry_unix_ms>|<len(socket_id)>:<socket_id>|<len(channel)>:<channel>|<jti>")
```

`len(...)` is the field's length in bytes, in decimal. The length
prefixes keep bytes from moving from one field into its neighbour, so a
MAC for one `(socket_id, channel)` pair cannot be reshaped into a valid
MAC for another. `signing_secret` is the per-boot secret from §4. `<jti>`
is 16 random bytes, hex-encoded (32 lowercase chars), generated fresh per
token. It is part of the MAC payload, so it cannot be swapped without
invalidating the signature.

Verification (`auth.VerifyTokenAgainst`) proceeds in order: split the
token into its three parts, parse the expiry, reject if expired, require
the `jti` to be exactly 32 lowercase hex characters, decode the MAC,
recompute it for `(expiry, socket_id, channel, jti)` and compare with
`hmac.Equal`, then check the `jti` against the server's replay cache. A
`jti` seen before is rejected with `AUTH_REPLAYED`, which makes every
token one-time-use; every other failure mode (missing, malformed,
expired, bad signature) surfaces as `AUTH_FAILED`. The replay cache is
swept once a minute and drops entries whose token has expired, so it
only holds tokens verified within roughly the last six minutes.

## 6. Channel naming

| Prefix          | Token required | Publish allowed by clients | Notes                                     |
| --------------- | -------------- | -------------------------- | ----------------------------------------- |
| `public-*`      | No             | Yes                        | Any subscriber can also publish.          |
| (any other)     | No             | Yes                        | Treated like `public-` for protocol purposes. |
| `private-*`     | Yes (HMAC)     | Yes                        | Subscribe requires a `token` bound to `socket_id`. |
| `presence-*`    | Yes (HMAC)     | Yes                        | Auth like `private-`; member-list events are not implemented. |
| `_wirefan-stats` | No | No (publish returns `RESERVED_CHANNEL`) | Read-only carve-out: clients may subscribe to receive server stats snapshots. |
| `_*` (any other underscore name) | n/a (client subscribe and publish both return `RESERVED_CHANNEL`) | No | Reserved for the server. |

Prefix matching is case-sensitive: `Private-x` is an ordinary public
channel. Channel names are server-wide, not scoped to an API key: every
connection that subscribes to a name joins the same channel, whichever
key it connected with. The table is about a key with full access. An API key
can also be limited to some channels, or to listening (§13.2).

Channel names must be non-empty, at most 128 bytes, and may not contain
C0 control characters (U+0000 to U+001F) or DEL (U+007F); violations
return `BAD_CHANNEL` on subscribe, unsubscribe and publish. Other
characters are accepted, including the C1 control characters U+0080 to
U+009F.

The reserved name in use today is `_wirefan-stats`, populated every 5
seconds by `hub.PublishStatsLoop` with a server-generated `event` frame
whose `data` holds integer counters: `connections`, `channels` (this
count includes `_wirefan-stats` itself), `published`,
`messages_published_total` (the same value as `published`) and `dropped`.
It is the single exception to the `_*` reservation: clients may subscribe
to exactly `_wirefan-stats` (the demo's live stats panel depends on
this), but publishing to it, and subscribing to any other `_`-prefixed
name, still returns `RESERVED_CHANNEL`.

## 7. Error codes

All emitted as `error` frames (§5.9). None close the WebSocket: the
client can keep using the connection. A client MUST treat a code it does
not recognize as a failure of the operation it answers (§14).

| Code                | `op`                      | Trigger                                                  |
| ------------------- | ------------------------- | -------------------------------------------------------- |
| `BAD_JSON`          | none                      | Frame body is not valid UTF-8 (checked first, so invalid bytes are never relayed to other clients), or could not be unmarshaled into the incoming envelope (for example invalid JSON, a JSON array, or a known field other than `ref` with the wrong JSON type). |
| `BAD_FRAME`         | none                      | Inbound WebSocket data frame was binary. The transport is text only (§2); the payload is not parsed or handled. |
| `BAD_CHANNEL`       | subscribe, unsubscribe, publish | Channel name empty, over 128 bytes, or contains a C0 control character or DEL. |
| `BAD_TYPE`          | none                      | `type` is missing or not one of `subscribe`, `unsubscribe`, `publish`. |
| `AUTH_FAILED`       | subscribe                 | `private-*`/`presence-*` subscribe with missing, malformed, expired, or invalid token. |
| `AUTH_REPLAYED`     | subscribe                 | Token that is valid for this connection and channel but whose `jti` was already used (tokens are single-use, §4). |
| `NOT_SUBSCRIBED`    | publish                   | `publish` to a channel this conn has not subscribed to.  |
| `RATE_LIMITED`      | subscribe, unsubscribe, publish | Per-API-key budget exceeded, or the part of it that one client address may use, if the server limits that. Publish, subscribe and unsubscribe all draw from both (see §9). |
| `RATE_LIMITED_CONN` | subscribe, unsubscribe, publish | Per-connection budget exceeded: the publish budget for `publish`, the control budget for `subscribe` and `unsubscribe` (see §9). |
| `RESERVED_CHANNEL`  | subscribe, publish        | Client publish targeted a `_`-prefixed channel, or subscribe targeted one other than `_wirefan-stats`. |
| `FORBIDDEN_SCOPE`   | subscribe, publish        | The API key may not publish, or may not use this channel (§13.2). Only a key that was created with `scopes` gets this, and it can still subscribe to `_wirefan-stats`. |
| `LIMIT_CHANNELS`    | subscribe                 | Conn already has as many active subscriptions as the server allows (default 64, `--max-channels-per-conn`). |
| `LIMIT_SUBSCRIBERS` | subscribe                 | Channel already has as many subscribers as the server allows (default 10 000, `--max-subscribers-per-channel`). |
| `SUBSCRIBE_FAILED`  | subscribe                 | Subscribe lost the race with the registry sweeper on all three of its attempts; safe for the client to retry (with a fresh token on `private-`/`presence-` channels, see §4). |

The server checks each frame in a fixed order and reports only the first
failure:

* `subscribe`: `BAD_CHANNEL`, `RESERVED_CHANNEL`, `FORBIDDEN_SCOPE`,
  `RATE_LIMITED_CONN`, `RATE_LIMITED`; then, if the connection already holds
  the channel, a `subscribed` ack; otherwise `AUTH_FAILED` / `AUTH_REPLAYED`,
  `LIMIT_CHANNELS`, then `LIMIT_SUBSCRIBERS` / `SUBSCRIBE_FAILED`.
* `unsubscribe`: `BAD_CHANNEL`, `RATE_LIMITED_CONN`, `RATE_LIMITED`.
* `publish`: `BAD_CHANNEL`, `RESERVED_CHANNEL`, `FORBIDDEN_SCOPE`,
  `NOT_SUBSCRIBED`, `RATE_LIMITED_CONN`, `RATE_LIMITED`.

## 8. WebSocket close codes

The server closes connections with these codes:

| Code | Constant            | Reason           | Cause                                         |
| ---- | ------------------- | ---------------- | --------------------------------------------- |
| 1001 | `GoingAway`         | `shutdown`       | Graceful shutdown: the `Hub.Drain` sweep closes every open connection, and a connection whose upgrade completes after the sweep started is closed the same way before `connected`. Connections still open when the 30 s drain window ends are force-closed at the TCP level. |
| 1002 | `ProtocolError`     | set by the WS library | `coder/websocket` detected a WebSocket protocol violation (for example reserved bits set, an unknown opcode or a malformed control frame). |
| 1008 | `PolicyViolation`   | `slow consumer`  | The client fell behind and its send buffer was full. Not sent if the operator chose to drop messages instead (see §11). |
| 1008 | `PolicyViolation`   | `key revoked`    | The connection's API key was revoked with `DELETE /v1/keys/{id}` (§13). Also sent, before any `connected` frame, to a connection whose upgrade overlapped the revoke. |
| 1009 | `MessageTooBig`     | set by the WS library | Inbound message exceeded the read limit (default 64 KiB, `--max-frame-bytes`, §9). |
| 1011 | `InternalError`     | `send chan full at start` | The `connected` frame could not be queued at connection start. The send buffer is new and empty at that point, so this is not expected in practice. |

Delivery of these close frames is best-effort. After a 1002 or 1009 the
server closes the TCP connection at once, and unread data from the peer
can turn that into a TCP reset that discards the close frame. A 1008 or
1001 close handshake that the peer does not complete is cut off by
closing the TCP connection.

When the client starts the close handshake, the server's reply echoes
the client's own code and reason. That echo is the only way a 1000
(`NormalClosure`) comes from the server.

A client observes 1006 (abnormal closure, never sent on the wire) when
the connection ends without a close frame. The server ends connections
that way when a peer fails the ping/pong liveness check (§12) and when a
write does not complete within 10 s (§12). A connection force-closed at
the end of the shutdown drain also shows 1006 if no close frame reached
it first.

Bad JSON is answered with a `BAD_JSON` error frame and the connection
stays open. A binary data frame is answered with `BAD_FRAME` the same
way. The server never sends 1003 (`UnsupportedData`).

## 9. Limits

| Limit                            | Default        | Set with                                         |
| -------------------------------- | -------------- | ------------------------------------------------ |
| Max inbound message size, and size of a `/v1/publish` body | 64 KiB | `--max-frame-bytes`            |
| Max channel name length          | 128 bytes      | fixed (`maxChannelNameLen` in `internal/conn/handler.go`) |
| Max `ref` length of a publish (§5.7) | 64 bytes   | fixed (`maxRefLen` in `internal/conn/handler.go`) |
| Max channel prefixes of an API key (§13.2) | 32   | fixed (`maxScopePrefixes` in `internal/server/rest.go`) |
| Max channels per connection      | 64             | `--max-channels-per-conn`                        |
| Max subscribers per channel      | 10 000         | `--max-subscribers-per-channel`                  |
| Rate per API key (publish, subscribe and unsubscribe combined), sustained / burst | 100 / sec, 200 | `--key-rate`, `--key-burst` |
| Rate per client address on one API key (publish, subscribe and unsubscribe combined), sustained / burst | off; IPv6 counted per /64 | `WIREFAN_KEY_IP_RATE`, `WIREFAN_KEY_IP_BURST` env |
| Publish rate per connection, sustained / burst | 50 / sec, 100 | `--conn-publish-rate`, `--conn-publish-burst` |
| Subscribe + unsubscribe rate per connection, sustained / burst | 20 / sec, 64 | the rate is fixed; the burst is the max channels per connection if that is more than 64 |
| Active conns per source IP       | 200; IPv6 counted per /64 | `WIREFAN_IP_CAP` env |
| Per-conn send buffer             | 320 messages; once it holds 64, at most 1 MiB | the number grows with the bursts above, as described below; the rest is fixed |
| Token TTL                        | 5 min          | fixed (`internal/server/rest.go`)                |

An operator can change the limits that name a flag or a variable, so a
client should act on the error codes in §7 instead of assuming these
numbers. [`DEPLOY.md`](DEPLOY.md) ("Tuning limits") has the range of each
flag. The defaults are in `internal/conn/conn.go`, except for the two per
client address or source IP (`parseKeyIPLimit` in `cmd/wirefan/main.go`,
`defaultIPCap` in `internal/server/upgrade.go`).

Every publish, subscribe and unsubscribe is charged first to the
connection's own bucket for its kind (publish, or control for subscribe
and unsubscribe), then to the per-API-key bucket, which is shared by
every connection opened with the same key. A request refused by a
per-connection bucket spends no per-key budget. A frame refused by an
earlier check in §7 (for example `BAD_CHANNEL`, `RESERVED_CHANNEL`,
`FORBIDDEN_SCOPE` or `NOT_SUBSCRIBED`) is not charged at all.

A `POST /v1/publish` (§13.1) belongs to no connection and is charged only
to the per-API-key bucket, the same one the key's connections use. It is
not charged either when an earlier check refuses it.

An operator can also limit how much of a key's budget one client address
may use: `WIREFAN_KEY_IP_RATE` sets the requests per second and
`WIREFAN_KEY_IP_BURST` the burst (twice the rate if unset). This is off
unless the rate is set. When it is on, a request that passes the
per-connection bucket is charged to the bucket of its client address on
that key, and only after that to the per-API-key bucket, so a request
refused there spends no per-key budget either. The answer is
`RATE_LIMITED` with the message `too many requests from this address for
this API key`, and a client should treat it like any other
`RATE_LIMITED`. Addresses are counted as in §3.2: IPv4 clients by their
full address, IPv6 clients by their /64 prefix. The limit does not apply
to `POST /v1/publish`, for which the caller needs the key's secret.

The send buffer holds `P + max(K, P + C) + 20` messages, but at least 320.
`K` is the burst per API key, `P` the publish burst per connection and `C`
the subscribe and unsubscribe burst per connection. That is room for an
answer to everything one connection may send at once. It is also more than
a burst within one API key's limits can bring a subscriber: by default 200
events and, if the subscriber publishes with a `ref` itself (§5.7), 100
`published` frames. So such a burst cannot by itself fill the buffer of a
subscriber that is reading. Two cases fall outside that: bursts from
several keys that reach one subscriber at the same moment, and a burst of
more than 64 messages that also totals more than 1 MiB, which fits only as
far as the subscriber drains it while it arrives. The server yields after
each admitted publish, so every event is handed to
each subscriber's socket before the next one is queued. That keeps a
single connection's burst clean only for subscribers whose connection
takes the data as fast as it is published, such as a reverse proxy on
the same host. A subscriber on a slower link, or any subscriber while
the server is short of CPU, is still closed with 1008 once more than 64
messages totalling more than 1 MiB are waiting for it, even though it is
reading. At the default message size, a burst of at most 64 messages, or
of less than 1 MiB in total, cannot be refused however slowly the
subscriber drains. For the publisher itself, a publish with a `ref` is two
messages: its `event` and its `published` frame. Several connections
publishing large bursts at the same moment on several CPUs, or on several
keys, still depend on draining and can close subscribers that are reading.
Requests to `/v1/publish`
count as one connection here if each is sent after the answer to the one
before it, and as several connections if they are in flight together.
The first 64 queued messages are accepted whatever their size, as long as
the queue stays within about 4 MiB in total. At the default message size
64 of them always fit. With `--max-frame-bytes` at 1 MiB only four
messages of that size do, so a short burst of them can close a subscriber
that is reading.
Under a drop policy (§11) a subscriber misses messages in all of these
cases instead of being closed.

## 10. Ordering guarantees

* **Single publisher → single subscriber, single channel:** FIFO. Each
  subscriber's send buffer is FIFO, and both `Fanout` implementations
  preserve publish order within a channel. With `--fanout=sharded` that
  holds because every channel maps to one worker queue. An app server that
  publishes with `POST /v1/publish` (§13.1) gets the same order if it sends
  each request after the 202 to the one before it. Requests in flight
  together have no order.
* **Cross-publisher:** No global ordering. Two publishers writing
  concurrently to the same channel interleave arbitrarily. Under the
  default `--fanout=per-conn`, different subscribers may observe their
  messages in different orders, because nothing serialises concurrent
  `Broadcast` calls on one channel. Under `--fanout=sharded` one worker
  handles each channel, so every subscriber sees the same interleaving.
  Clients MUST NOT rely on either behaviour.
* **Cross-channel:** No ordering. Under `--fanout=sharded`, one
  publisher's events on two different channels may go through different
  worker queues and can then reach a subscriber of both out of order.
* **At-most-once delivery.** A subscriber that cannot keep up is
  disconnected or, if the operator chose so, misses events without being
  told (see §11). Events published while a client is disconnected are not
  replayed. No resend or sequence number is provided.

`event.id` is a ULID, so it embeds the millisecond at which the server
assigned it. It identifies an event; it MUST NOT be relied on for
cross-publisher ordering.

## 11. Backpressure policies

When a subscriber's per-conn send buffer is full (320 messages, or more
than 1 MiB once it holds 64; see section 9), a policy decides what happens
to the event. The operator picks one with `--slow-consumer-policy`. It
applies to every connection and channel of the server:

| `--slow-consumer-policy` | When the buffer is full                                    |
| ------------------------ | ---------------------------------------------------------- |
| `disconnect` (default)   | The event is not queued, and the conn is closed with **1008** (PolicyViolation), reason `slow consumer`. No `error` frame is sent. |
| `drop-oldest`            | The message that has waited longest is dropped, and the event is queued. If it still does not fit (an ack or error frame took the freed slot, or the dropped message was smaller than the event), the event is dropped as well. |
| `drop-newest`            | The event is dropped.                                      |

Each dropped message increments `wirefan_messages_dropped_total`, with the
reason `slow_consumer`, `drop_oldest` or `drop_newest`. In the code the
policies are `PolicyDisconnect`, `PolicyDropOldest` and `PolicyDropNewest`
(`internal/conn/policy.go`).

Under either drop policy:

* **A client is not told that it missed an event**, on any channel, and
  cannot tell from the events it does get. Dropping suits data of which
  only the latest value matters, such as a dashboard or cursor positions.
* A client can still be disconnected for being slow. The server ends the
  connection without a close frame (1006) when it cannot write a message
  within 10 s, or when a ping is not answered within 10 s (§12), and a ping
  waits behind everything already sent. So these policies help a client
  that is slow, not one that has stopped reading.

Acks (`subscribed`, `unsubscribed`, `published`) and `error` frames share
the same buffer. An ack is dropped if the buffer is full. An `error` frame
is dropped earlier, once as many messages are waiting as the connection's own
requests can bring it at once (`2P + C` in section 9, 264 by default), so that
the answers to refused requests leave room for events. Both are dropped
silently; this does not disconnect the client. Under `drop-oldest` one that is
already queued can be dropped too, to make room for an event, and is then
counted like an event. Either way the client gets no answer to its request and
has to time out by itself.

## 12. Heartbeat

* The server sends a WebSocket `Ping` every **30 s** (`pingInterval`
  in `conn.go`).
* It waits up to **10 s** (`pongWait`) for the `Pong`. If the `Pong`
  does not arrive in time, the server drops the connection without a
  close frame, so the client sees **1006**. A dead or silent peer is
  therefore dropped within about 40 s.
* There is no read deadline. A client that answers pings stays
  connected indefinitely, even if it never sends a frame; listen-only
  clients need no application-level heartbeat.
* `Pong` handling is internal to `coder/websocket`; clients do not
  send or interpret heartbeat frames as JSON. Browsers running the
  W3C WebSocket API reply to pings automatically.
* Write timeout is **10 s** (`writeDeadline`); a write that does not
  finish in time ends the connection without a close frame (1006).

## 13. REST control plane

Endpoints are split across two listeners. The **public listener**
(`--listen`, default `:8080`) carries the data plane and the two
endpoints app servers call; the **admin listener** (`--admin-addr`,
default `127.0.0.1:6060`, loopback on purpose) carries key management,
metrics, and profiling.

Public listener:

| Method | Path                  | Auth                          | Purpose                                |
| ------ | --------------------- | ----------------------------- | -------------------------------------- |
| GET    | `/v1/connect`         | `?key=<id>`                   | WebSocket upgrade (§3).                |
| POST   | `/v1/auth/sign`       | `Bearer <id>:<secret>` (prefix optional) | Sign a `private-` or `presence-` channel token. Body: `{socket_id, channel}`. Returns `{token}`. Status codes in §4. |
| POST   | `/v1/publish`         | `Bearer <id>:<secret>` (prefix optional) | Publish an event without a WebSocket. Body: `{channel, data}`. Returns 202 `{id}`. Status codes in §13.1. |
| GET    | `/v1/health`          | none                          | `200 ok` while serving; `503 draining` during shutdown. |
| GET    | `/v1/ready`           | none                          | `200 ready` while serving with API keys that can be read (it tries one of them); `503 draining` during shutdown; `503 key store unavailable` when they cannot be read, which is then also the answer of `/v1/connect` (§3.2), `/v1/auth/sign` (§4) and `/v1/publish` (§13.1), or when that takes longer than 1 second, a limit those three do not have. |
| GET    | `/`                   | none                          | Embedded demo client (web/).           |

Admin listener:

| Method | Path                  | Auth                          | Purpose                                |
| ------ | --------------------- | ----------------------------- | -------------------------------------- |
| POST   | `/v1/keys`            | `Bearer <admin_token>`        | Create API key. Body: `{"name": "..."}` (non-empty), with an optional `scopes` that limits what the key may do (§13.2). Unknown fields are refused with 400. Returns 201 `{id, name, secret}` (secret shown once). |
| GET    | `/v1/keys`            | `Bearer <admin_token>`        | List keys: `id`, `name`, `created_at`, `scopes` for a key that has some, `previous_valid_until` while an old secret still works (§13.3), and `revoked_at` once revoked. No secrets. |
| DELETE | `/v1/keys/{id}`       | `Bearer <admin_token>`        | Revoke a key: 204, or 404 for an unknown id. See below. |
| POST   | `/v1/keys/{id}/rotate` | `Bearer <admin_token>`       | Give a key a new secret. Returns 201 `{id, name, secret, previous_valid_until}` (secret shown once). Status codes in §13.3. |
| GET    | `/metrics`            | none (loopback-bound)         | Prometheus exposition.                 |
| ANY    | `/debug/pprof/*`      | none (loopback-bound)         | Standard `net/http/pprof` endpoints.   |

The `/v1/keys` routes require `Authorization: Bearer <admin_token>`,
with the exact `Bearer ` prefix, and answer 401 `unauthorized`
otherwise. `/metrics` and `/debug/pprof/*` check nothing; they rely
entirely on the admin listener being bound to loopback or an internal
network.

Revoking a key refuses it from then on: `/v1/connect`, `/v1/auth/sign`
and `/v1/publish` answer 401 for it. Every WebSocket still open with that
key is closed with **1008**, reason `key revoked`. Those closes run
asynchronously, so the 204 can arrive before they finish.

The admin token is **persisted, not printed**. Resolution order at
boot: the `WIREFAN_ADMIN_TOKEN` env var if set; else the contents of
`<state-dir>/admin.token` (`WIREFAN_STATE_DIR`, default `./var`); else
a freshly generated token written to that file with mode 0600 and
reused on every subsequent boot. Operators retrieve it by reading the
file.

### 13.1 `POST /v1/publish`

Publishes one event for an app server that has no WebSocket open:

```
POST /v1/publish
Authorization: Bearer <id>:<secret>

{ "channel": "private-room42", "data": { "msg": "hello", "from": "alice" } }
```

The credentials are written as for `/v1/auth/sign` (§4). `channel` and
`data` are those of a `publish` frame (§5.7), and every subscriber of the
channel gets the same `event` frame (§5.8) as if the publish had come in
over a WebSocket. The app server does not have to be subscribed. It needs no
token for a `private-` or `presence-` channel, because with the secret it
could have one signed for any channel the key may use.

The server makes these checks in order and answers the first one that fails:

| HTTP | Body                                  | When                                   |
| ---- | ------------------------------------- | -------------------------------------- |
| 503  | `draining`                            | The server is shutting down, so its subscribers are being disconnected. Retry with backoff. |
| 401  | `bad credentials`                     | The credentials are missing or contain no `:`, the key is unknown or revoked, or the secret is wrong. Checked before the body is read, and again once it has arrived. |
| 503  | `key store unavailable`               | The key store could not be read, so the credentials were not checked. Retry with backoff. |
| 413  | `body exceeds <n> bytes`              | The body is longer than a WebSocket message may be (default 65536 bytes, `--max-frame-bytes`, §9). |
| 400  | `bad request: ` and the reason        | The body is not valid UTF-8 or is not one JSON object, it has a field other than `channel` and `data`, or `channel` is not a valid name (§6) or starts with `_`. |
| 403  | `this API key may not publish` or `this API key may not use this channel` | The scopes of the key do not allow it (§13.2). |
| 429  | `too many publishes for this API key` | The budget of the API key is used up (§9). `Retry-After` is `1`. |
| 202  | `{"id": "..."}`                       | Otherwise. `id` is the `id` of the event. |

A 202 means that the server took the event, not that anybody received it. A
channel without subscribers gets a 202 too, and delivery is at most once
(§10). If the answer gets lost, the event may have been sent, and publishing
it again then sends a second event with another `id`. If that matters, put an
id of your own in `data`.

A body field that the server does not know is an error here, unlike in a
frame (§14), so that nobody relies on an option that this version does not
have. The replies carry no CORS headers, because the secret must never be in
a browser.

### 13.2 Key scopes

A key may do everything unless `POST /v1/keys` gets `scopes` for it:

```
POST /v1/keys
Authorization: Bearer <admin_token>

{ "name": "news page", "scopes": { "publish": false, "channel_prefixes": ["public-news-"] } }
```

| Field              | Type             | Meaning                                |
| ------------------ | ---------------- | -------------------------------------- |
| `publish`          | boolean          | `false`: the key may not publish. Missing or `true`: it may. |
| `channel_prefixes` | array of strings | The key may use only the channels whose name starts with one of these. Missing: any channel. |

What the scopes do not allow gets `FORBIDDEN_SCOPE` on a WebSocket (§7) and
403 from `/v1/auth/sign` (§4) and `/v1/publish` (§13.1).

* A key with `publish` set to `false` can subscribe and sign tokens. It
  cannot publish, neither on a WebSocket nor with `/v1/publish`.
* `channel_prefixes` applies to subscribing, publishing and signing. Prefixes
  are compared like those in §6, so upper and lower case differ. An
  `unsubscribe` is not checked, and every key can subscribe to
  `_wirefan-stats`.
* A `private-` or `presence-` channel still needs a token.

Scopes are fixed when the key is made. The server answers 400, says why and
makes no key if

* the scopes limit nothing (`{}`, or only `"publish": true`),
* `channel_prefixes` is empty, has more than 32 entries, or has one that is
  empty, starts with `_` or could not start a valid channel name (§6),
* there is a field other than these two, a `null` or a value of another type,
* something follows the JSON object in the body. With a brace in the wrong
  place that can be the `scopes`.

Scopes limit a key and not a channel. Channel names are server-wide (§6), so
whoever knows the id of another key, one that may publish, can publish with it
to every channel they can subscribe to. [`DEPLOY.md`](DEPLOY.md) section 6
shows which keys a web page and its app server should have.

### 13.3 Secret rotation

`POST /v1/keys/{id}/rotate` gives a key a new secret:

```
POST /v1/keys/01.../rotate?grace=1h
Authorization: Bearer <admin_token>

201 Created

{ "id": "01...", "name": "app", "secret": "<64 hex characters>",
  "previous_valid_until": "2026-12-26T09:15:04.123Z" }
```

The rest of the key stays: its `id`, its scopes, the connections opened with it
and the tokens already signed. Only the app server that has the secret needs the
new one. Until `previous_valid_until`, `/v1/auth/sign` and `/v1/publish` accept
the old secret as well. `grace` says how long that is:

| Query                | The old secret works                       |
| -------------------- | ------------------------------------------ |
| none                 | for another 24 hours.                      |
| `?grace=<duration>`  | for that long, at most `720h` (30 days). A duration is a number with the unit `s`, `m` or `h`, such as `30m`, or several of them, such as `1h30m`. |
| `?grace=0`           | no longer. The answer has no `previous_valid_until`. |

A key has at most two secrets that work. If it gets another new one before
`previous_valid_until`, the oldest stops at once.

| HTTP | Body                       | When                                   |
| ---- | -------------------------- | -------------------------------------- |
| 401  | `unauthorized`             | The admin token is missing or wrong.   |
| 400  | `bad request: ` and the reason | `grace` is no duration from 0 to 720h, the query has anything besides one `grace`, or the request has a body. A `grace` that is wrong or in the wrong place never gets the 24 hours. |
| 404  | `not found`                | There is no key with this `id`.        |
| 409  | `key is revoked`           | The key is revoked, and stays so.      |
| 201  | the JSON above             | Otherwise.                             |

After any answer but 201, the key has the secrets that it had before.

A rotate neither closes a connection nor voids a token, not even with
`?grace=0`. [`DEPLOY.md`](DEPLOY.md) section 6 says what to do about those when
a secret has leaked.

## 14. Versioning

The current protocol identifier is **`v1`**, broadcast in every
`connected` frame's `version` field. Clients SHOULD assert this value
on connect.

Compatibility rules for v1, as promised in
[`COMPATIBILITY.md`](COMPATIBILITY.md):

* Within 1.x, nothing listed there is removed or renamed, and nothing
  changes meaning. Minor releases may add optional fields to frames,
  new error codes and new frame types.
* Servers accept and ignore unknown JSON fields on inbound frames.
* Clients MUST ignore JSON fields they do not recognize, and MUST treat
  an unknown error `code` as a failure of the operation it answers.
* The subscribe token is an opaque string whose layout (§5.10) may
  change in any release.

A breaking protocol change would ship as **`v2`** on a new path
(`/v2/connect`) in a 2.0 release, with a published schedule for
retiring `v1`.
