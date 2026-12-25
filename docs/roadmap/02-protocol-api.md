# 02. Protocol and API

Epic label: `epic:protocol-api`. Estimate: 21 h, of which 16 h shipped in
v1.1 and 5 h are not scheduled.

## Goal

1. Let an app server publish to a channel with one HTTP request instead of
   holding a subscribed WebSocket. Shipped in v1.1.
2. Let a WebSocket publisher learn the id the server assigned to its event
   and match failures to the publish that caused them. Shipped in v1.1.
3. Enforce the text-only rule that `docs/PROTOCOL.md` section 2 already
   states. Shipped in v1.1.
4. Describe the REST API in a machine-readable spec that cannot drift from
   the router. Not scheduled.

## Current state

* **An app server publishes over HTTP.** `POST /v1/publish` is mounted next
  to `/v1/auth/sign` (`internal/server/rest.go: RegisterPublic`). On a
  WebSocket, `internal/conn/handler.go: handlePublish` still refuses with
  `NOT_SUBSCRIBED` unless the connection holds the channel, and the
  publisher still receives its own event (`docs/PROTOCOL.md` 5.7).
* **A publish is confirmed on request.** A `publish` frame with a `ref` gets
  a `published` frame or an `error` with the same `ref`. Without a `ref` a
  successful publish is still not acknowledged.
* **Binary frames are refused.** `internal/conn/pumps.go: readPump` answers
  them with `BAD_FRAME`.
* **No machine-readable spec.** No `openapi.yaml` exists. The REST API is
  documented as prose tables in `docs/PROTOCOL.md` sections 4 and 13.

## Shipped in v1.1

### `POST /v1/publish`

[#66](https://github.com/EthanY33/wirefan/issues/66). `docs/PROTOCOL.md`
13.1 has the request, the checks in their order and all the answers.

Built differently from the plan, or settled while building:

* The optional `exclude_socket_id` was left out. A request with it gets
  `400`, like any unknown field, so a later 1.x can still add it. It would
  skip one subscriber in the hub-level send loop, for an app server that
  relays a browser's action to everyone except that browser.
* The shared function is `conn.Publish` instead of `conn.BuildEvent`. It
  builds the frame, counts the publish and hands it to the fanout, so REST
  and WebSocket publishes cannot differ.
* The handler looks a channel up and never creates one. A channel without
  subscribers gets a `202` with an id, and the registry stays as it is.
* Three answers were added to the planned table: `503 draining`, `503 key
  store unavailable`, and `403` for what the scopes of a key do not allow.
* The body may be as long as a WebSocket message, so the cap follows
  `--max-frame-bytes`.
* Of the rate limits only the key's own applies. A `429` counts as
  `wirefan_rate_limited_total{scope="key",op="publish"}`.

### Publish ack

[#67](https://github.com/EthanY33/wirefan/issues/67). `docs/PROTOCOL.md` 5.7
has the rules for `ref` and `published`, and `clients/js/README.md`
("Confirmed publishes") says what each outcome of `publishWithAck()` means.

* `published` goes out after the broadcast. It says that the server accepted
  the publish, not that anybody received it, and it can arrive before or
  after the publisher's own event.
* A `ref` counts only if it is a string of 1 to 64 bytes without control
  characters. Anything else is ignored, as if the field were absent.
* `FORBIDDEN_SCOPE` echoes the `ref` as well.
* `publishWithAck()` keeps its calls in a map of their own, by `ref`. The
  planned `#pending` list goes by kind and channel, which cannot tell two
  publishes to one channel apart.
* The send queue has 320 slots, because a burst within the limits can now
  bring one client 200 events and 100 `published` frames.

### Text-only inbound frames

[#48](https://github.com/EthanY33/wirefan/issues/48). Shipped as designed. A
binary frame gets a `BAD_FRAME` error without `op` or `channel`, it is not
processed, and the connection stays open.

## Not scheduled

The issue of this item is closed. Its design is kept here in full.

### OpenAPI spec

Not scheduled ([#65](https://github.com/EthanY33/wirefan/issues/65), 5 h),
because nothing in the project needs a machine-readable spec yet.
`docs/PROTOCOL.md` sections 4 and 13 already list every route with its auth,
request body and answers. A spec would be a second copy of the same tables
to keep in step, with a YAML parser and a linter to maintain. It becomes
worth building once somebody wants generated clients.

The design is `docs/openapi.yaml` (OpenAPI 3.1) with two `servers` entries
(public and admin listener), the two bearer schemes, every status code and
plain-text body from `docs/PROTOCOL.md` 4 and 13, and the
101/401/403/429/503 answers of `/v1/connect`. A Go test in `internal/server`
parses the spec and asserts that its method and path pairs equal the routes
registered by `RegisterPublic`, `RegisterAdmin` and `server.go`, so a route
added without a spec entry fails `go test`. A pinned linter (Redocly CLI or
Spectral) runs in `ci.yml`. The spec covers HTTP only. An AsyncAPI document
for the WebSocket frames is not part of it.

What to know before building it:

* `go.mod` has no YAML module, so the Go test adds a dependency.
* The spec was meant to land before `POST /v1/publish`. That route is there
  now, so the spec has to cover what v1.1 added: `/v1/publish`, `/v1/ready`,
  `/v1/keys/{id}/rotate` and the `scopes` of `POST /v1/keys`.
* Two checks belong to the acceptance: generate a client with
  openapi-generator and try it against a server, and link the spec from the
  docs table in `README.md`.

## Protocol and API changes

| Change | Kind under COMPATIBILITY.md | Status |
| ------ | --------------------------- | ------ |
| `POST /v1/publish` on the public listener | New path | v1.1 |
| Optional `ref` on `publish` | New optional field | v1.1 |
| New frame type `published` (Server to Client) | New frame type | v1.1 |
| Optional `ref` on `error` | New optional field | v1.1 |
| New error code `BAD_FRAME` | New error code | v1.1 |
| `docs/openapi.yaml` | Documentation | not scheduled |

## Compatibility impact

The changes in v1.1 are additions allowed in a 1.x minor. A 1.0 client never
sends `ref`, so it never receives `published`. Clients already must treat an
unknown error code as a failure (`docs/PROTOCOL.md` 7, 14). A client that
sent binary frames was already violating a MUST in `docs/PROTOCOL.md` 2, and
the CHANGELOG lists that change as a conformance fix.

## Task breakdown

| Order | Issue | Est. | Status |
| ----- | ----- | ---- | ------ |
| 1 | [#48](https://github.com/EthanY33/wirefan/issues/48) Text-only inbound frames | 2 h | v1.1 |
| 2 | [#65](https://github.com/EthanY33/wirefan/issues/65) OpenAPI spec | 5 h | not scheduled |
| 3 | [#66](https://github.com/EthanY33/wirefan/issues/66) `POST /v1/publish` | 8 h | v1.1 |
| 4 | [#67](https://github.com/EthanY33/wirefan/issues/67) Publish ack | 6 h | v1.1 |

## Test plan

Shipped with v1.1:

* `TestBinaryFrameRejectedWithBADFrame` in `internal/conn`: a binary frame
  that holds a valid subscribe gets `BAD_FRAME` and no subscription.
* `internal/server/publish_test.go`: a subscriber gets the same `event` from
  a REST publish and from a WebSocket publish, every refusal, a channel
  without subscribers, and REST publishes while channels come and go.
* `TestPublishAck` in `internal/conn`, `clients/js/test/client.test.ts`, and
  `clients/js/test/integration.test.ts` against the real server.

For the OpenAPI spec: the route-parity test fails when a route is added
without a spec entry (checked by temporarily adding one), and the linter
passes in CI.

## Known gaps

* A client that sends `Connection: close`, as Python's `urllib` does, can
  get a connection reset instead of the `401` from `/v1/auth/sign` or
  `/v1/publish`. Both refuse before they have read the body.
* Large bursts from several connections at the same moment can still close a
  subscriber that is reading, whether they come over WebSockets or as
  parallel `/v1/publish` requests. `docs/PROTOCOL.md` section 9 has the
  cases.

## Open questions

* Should `exclude_socket_id`, if it is added, require that the socket was
  opened with the calling key? Excluding a foreign socket only hides one
  delivery from it, so the risk is low.
