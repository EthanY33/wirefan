package conn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/EthanY33/wirefan/internal/auth"
	"github.com/EthanY33/wirefan/internal/fanout"
	"github.com/EthanY33/wirefan/internal/hub"
	"github.com/EthanY33/wirefan/internal/metrics"
	"github.com/EthanY33/wirefan/internal/registry"
	"github.com/oklog/ulid/v2"
)

// Cap on channel-name byte length. Combined with the per-conn channel cap
// (Limits), this bounds how much registry memory a single connection can pin.
// Without it, an authenticated peer can spam subscribes with random
// 1 MiB names; the registry never garbage-collects, so memory grows
// monotonically with attacker effort.
const maxChannelNameLen = 128

// ValidateChannelName enforces the channel-name rules shared by the WS
// protocol, POST /v1/auth/sign and POST /v1/publish: non-empty, at most
// maxChannelNameLen bytes, no control characters. POST /v1/keys holds the
// channel prefixes of a key's scopes to them too.
func ValidateChannelName(name string) error {
	if name == "" {
		return errors.New("channel name is empty")
	}
	if len(name) > maxChannelNameLen {
		return fmt.Errorf("channel name exceeds %d bytes", maxChannelNameLen)
	}
	if hasControlChar(name) {
		return errors.New("channel name contains control character")
	}
	return nil
}

func hasControlChar(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

type incoming struct {
	Type    string          `json:"type"`
	Channel string          `json:"channel"`
	Token   string          `json:"token,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
	Ref     json.RawMessage `json:"ref,omitempty"` // raw, so that no type of ref makes the message malformed
}

// Cap on the byte length of a publish's ref, which the answer repeats.
const maxRefLen = 64

// publishRef returns the ref of a publish, a string the client chose to get an
// answer and to recognize it, or "" if there is none. A ref that is not a string,
// is longer than maxRefLen or has a control character counts as none. It does
// not refuse the publish, because servers up to 1.0.2 ignored the field.
func (msg incoming) publishRef() string {
	if msg.Type != "publish" || len(msg.Ref) == 0 {
		return ""
	}
	var ref string
	if json.Unmarshal(msg.Ref, &ref) != nil || len(ref) > maxRefLen || hasControlChar(ref) {
		return ""
	}
	return ref
}

// Channel-name ACLs.
//
// The original handler treated anything not starting with `private-` as
// public, no auth required, and rejected `_`-prefixed names only on publish.
// That's two gaps:
//
//  1. `presence-` is a Pusher-protocol convention for authenticated
//     channels with member metadata; without explicit handling, an attacker
//     could subscribe to `presence-room-1` unauthenticated and read every
//     publish to it.
//
//  2. Subscribe ignored `_`-prefixed names, so an attacker could grab a
//     reserved channel before the server ever uses it. Reject on both
//     subscribe and publish.
//
// The split is data-driven so future prefixes are a one-liner.

const reservedChannelPrefix = "_"

// statsChannel is the one reserved channel clients may subscribe to,
// read-only. The server's hub.PublishStatsLoop broadcasts metric snapshots
// on it and the bundled demo page renders them as live stat tiles. Client
// publish to it is still rejected (handlePublish checks ChannelReserved
// before anything else, and POST /v1/publish checks it too), and every other
// "_"-prefixed name stays fully reserved on both subscribe and publish. The
// snapshot payload contains only aggregate counters (connections, channels,
// published, dropped), so exposing it read-only leaks no per-tenant or
// per-channel data.
const statsChannel = "_wirefan-stats"

// reservedSubscribeAllowed reports whether a client may subscribe to a reserved
// channel name. Only the stats channel is exempt from the reservation.
func reservedSubscribeAllowed(name string) bool {
	return name == statsChannel
}

// authRequiredPrefixes are channel name prefixes that require a signed token
// on subscribe. The token is verified against the channel name (and socket
// id), so a token for `private-alpha` cannot subscribe `private-bravo`.
var authRequiredPrefixes = []string{"private-", "presence-"}

// ChannelReserved reports whether name is one the server keeps for itself.
// Nobody may publish to such a channel, over a socket or with POST /v1/publish.
func ChannelReserved(name string) bool {
	return strings.HasPrefix(name, reservedChannelPrefix)
}

// ChannelRequiresAuth reports whether subscribing to name needs a signed
// token (a private- or presence- channel). POST /v1/auth/sign refuses to
// mint tokens for any other channel.
func ChannelRequiresAuth(name string) bool {
	for _, p := range authRequiredPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func (c *Conn) handle(ctx context.Context, raw []byte) {
	// json.Unmarshal accepts any byte above 0x1f inside a string, and
	// json.RawMessage keeps publish data byte for byte, so without this check
	// invalid UTF-8 would be relayed inside text frames. RFC 6455 makes a
	// browser fail the connection when that happens, so one such publish
	// would disconnect every browser subscribed to the channel.
	if !utf8.Valid(raw) {
		c.sendError("BAD_JSON", "message is not valid UTF-8")
		return
	}
	var msg incoming
	if err := json.Unmarshal(raw, &msg); err != nil {
		c.sendError("BAD_JSON", "malformed message")
		return
	}
	switch msg.Type {
	case "subscribe", "unsubscribe", "publish":
		if err := ValidateChannelName(msg.Channel); err != nil {
			c.sendOpError(msg, "BAD_CHANNEL", err.Error())
			return
		}
	}
	switch msg.Type {
	case "subscribe":
		c.handleSubscribe(msg)
	case "unsubscribe":
		c.handleUnsubscribe(msg)
	case "publish":
		c.handlePublish(ctx, msg)
	default:
		c.sendError("BAD_TYPE", "unknown message type")
	}
}

// maxSubscribeRetries bounds how many times handleSubscribe re-attempts
// GetOrCreate when the registry GC races with the subscribe. Three is more
// than enough — Sweep runs at the minute scale, the retry window is the
// time between two registry calls, so >1 retry would be a hot bug.
const maxSubscribeRetries = 3

func (c *Conn) handleSubscribe(msg incoming) {
	if ChannelReserved(msg.Channel) && !reservedSubscribeAllowed(msg.Channel) {
		c.sendOpError(msg, "RESERVED_CHANNEL", "channel name reserved for server use")
		return
	}
	// A key limited to some channels may still read the stats channel, which
	// holds only totals.
	if !reservedSubscribeAllowed(msg.Channel) && !c.scopes.AllowsChannel(msg.Channel) {
		c.sendOpError(msg, "FORBIDDEN_SCOPE", "this API key may not use this channel")
		return
	}
	if !c.allowControl(msg) {
		return
	}
	// A channel this conn already holds is acked before the token check: a
	// re-subscribe grants nothing new, so demanding a token (and burning it
	// in the replay cache) would only break clients that repeat a subscribe.
	// handle runs solely on readPump, so the channel cannot be added to
	// c.subs between this check and the insert below.
	c.subsMu.Lock()
	_, already := c.subs[msg.Channel]
	c.subsMu.Unlock()
	if already {
		c.sendAck("subscribed", msg.Channel)
		return
	}
	if ChannelRequiresAuth(msg.Channel) {
		if err := auth.VerifyTokenAgainst(c.signingSecret, c.socketID, msg.Channel, msg.Token, c.replayCache); err != nil {
			metrics.AuthFails.Inc()
			if errors.Is(err, auth.ErrTokenReplayed) {
				c.sendOpError(msg, "AUTH_REPLAYED", "token already used")
				return
			}
			c.sendOpError(msg, "AUTH_FAILED", "invalid token")
			return
		}
	}
	c.subsMu.Lock()
	if len(c.subs) >= c.limits.MaxChannelsPerConn {
		c.subsMu.Unlock()
		c.sendOpError(msg, "LIMIT_CHANNELS", "max channels per conn")
		return
	}
	var ch *registry.Channel
	var subErr error
	for i := 0; i < maxSubscribeRetries; i++ {
		ch = c.registry.GetOrCreate(msg.Channel)
		subErr = hub.Subscribe(ch, c, c.limits.MaxSubscribersPerChannel)
		if subErr == nil {
			break
		}
		if errors.Is(subErr, hub.ErrChannelDeleted) {
			continue
		}
		break
	}
	if subErr != nil {
		c.subsMu.Unlock()
		if errors.Is(subErr, hub.ErrTooManySubs) {
			c.sendOpError(msg, "LIMIT_SUBSCRIBERS", "max subscribers per channel")
			return
		}
		c.sendOpError(msg, "SUBSCRIBE_FAILED", subErr.Error())
		return
	}
	c.subs[msg.Channel] = ch
	c.subsMu.Unlock()
	c.sendAck("subscribed", msg.Channel)
}

func (c *Conn) handlePublish(ctx context.Context, msg incoming) {
	if ChannelReserved(msg.Channel) {
		c.sendOpError(msg, "RESERVED_CHANNEL", "channel name reserved for server use")
		return
	}
	// Like the check in handleSubscribe, before the rate limits: a page that
	// keeps trying what its key may not do uses up nothing the key's other conns
	// share.
	if !c.scopes.MayPublish() {
		c.sendOpError(msg, "FORBIDDEN_SCOPE", "this API key may not publish")
		return
	}
	if !c.scopes.AllowsChannel(msg.Channel) {
		c.sendOpError(msg, "FORBIDDEN_SCOPE", "this API key may not use this channel")
		return
	}
	c.subsMu.Lock()
	ch, ok := c.subs[msg.Channel]
	c.subsMu.Unlock()
	if !ok {
		c.sendOpError(msg, "NOT_SUBSCRIBED", "must subscribe before publish")
		return
	}
	// Per-conn bucket first: a publish this socket's own limit rejects must
	// not also spend the per-key budget every other conn on the key shares.
	if !c.connRate.Allow() {
		c.sendRateLimited(msg, "conn", "too many publishes on this connection")
		return
	}
	if !c.allowKey(msg, "too many publishes for this API key") {
		return
	}
	id := Publish(ctx, c.fanout, ch, msg.Channel, msg.Data)
	if ref := msg.publishRef(); ref != "" {
		// This says that the fanout has the event, not that anybody received it.
		b := marshalFrame(map[string]string{"type": "published", "channel": msg.Channel, "ref": ref, "id": id})
		c.send.offer(b) // dropped when the queue is full
	}
}

// Publish sends data to the subscribers of ch, the channel called name, and
// returns the id of the event. handlePublish and POST /v1/publish both end
// here, so a subscriber gets the same frame either way. The caller has made
// every check: a valid name that is not reserved, data that is valid UTF-8, the
// scopes of the API key, and the rate limits. ch is nil when the registry has no
// such channel. There is nobody to send to then, but the publish was accepted,
// so it still counts and gets an id.
func Publish(ctx context.Context, f fanout.Fanout, ch *registry.Channel, name string, data json.RawMessage) string {
	id := ulid.Make().String()
	metrics.Published.Inc()
	if ch == nil {
		return id
	}
	out := marshalFrame(map[string]any{
		"type":    "event",
		"channel": name,
		"data":    data,
		"id":      id,
	})
	start := time.Now()
	f.Broadcast(ctx, ch, out)
	metrics.Latency.Observe(time.Since(start).Seconds())
	// Yield so a subscriber's writePump gets a turn between frames. Without
	// it readPump queues every frame already in its socket buffer for every
	// subscriber before any writePump runs, and an admitted burst larger
	// than sendQueueBytes closed conns that were reading normally.
	runtime.Gosched()
	return id
}

// allowControl charges a subscribe or unsubscribe to the per-conn control
// bucket and then the shared ones (allowKey), answering msg with the matching
// error when one is empty. The per-conn check comes first so one socket
// spamming control frames exhausts only its own budget, never the key's.
func (c *Conn) allowControl(msg incoming) bool {
	if !c.controlRate.Allow() {
		c.sendRateLimited(msg, "conn", "too many control ops on this connection")
		return false
	}
	return c.allowKey(msg, "too many control ops")
}

// allowKey charges msg to the buckets this conn shares with others: the one
// for its client address on its API key, if that limit is on, and then the
// one for the whole key. When one is empty it answers msg and returns false;
// keyMessage is what the client reads if it is the key's. The address comes
// first so that one address, refused, takes nothing more from the budget
// everyone on the key shares.
func (c *Conn) allowKey(msg incoming, keyMessage string) bool {
	if c.keyIPLimit != nil && !c.keyIPLimit.Allow(c.keyIPBucket) {
		c.sendRateLimited(msg, "key_ip", "too many requests from this address for this API key")
		return false
	}
	if !c.rateLimit.Allow(c.apiKeyID) {
		c.sendRateLimited(msg, "key", keyMessage)
		return false
	}
	return true
}

// sendRateLimited counts and answers a msg that a rate limit refused. scope
// says whose limit it was, as a label of wirefan_rate_limited_total: "conn",
// "key_ip" or "key".
func (c *Conn) sendRateLimited(msg incoming, scope, message string) {
	op := "control"
	if msg.Type == "publish" {
		op = "publish"
	}
	metrics.RateLimited.WithLabelValues(scope, op).Inc()
	code := "RATE_LIMITED"
	if scope == "conn" {
		code = "RATE_LIMITED_CONN"
	}
	c.sendOpError(msg, code, message)
}

func (c *Conn) handleUnsubscribe(msg incoming) {
	if !c.allowControl(msg) {
		return
	}
	c.subsMu.Lock()
	ch, ok := c.subs[msg.Channel]
	if !ok {
		c.subsMu.Unlock()
		c.sendAck("unsubscribed", msg.Channel)
		return
	}
	delete(c.subs, msg.Channel)
	c.subsMu.Unlock()
	hub.Unsubscribe(ch, c)
	// Empty channels are GC'd asynchronously by registry.SweepLoop. Subscribers
	// arriving after Sweep marks a channel Deleted retry GetOrCreate, which
	// returns a fresh non-deleted channel.
	c.sendAck("unsubscribed", msg.Channel)
}

// marshalFrame encodes an outbound frame without HTML escaping. By default
// encoding/json rewrites '<', '>' and '&' as six-byte \u00XX sequences, and it
// does so inside json.RawMessage too, so a relayed publish payload could grow
// up to 6x before being copied to every subscriber. Frames go to WebSocket
// clients, never into an HTML document, so the escaping buys nothing.
func marshalFrame(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

func (c *Conn) sendAck(typ, channel string) {
	b := marshalFrame(map[string]string{"type": typ, "channel": channel})
	c.send.offer(b) // dropped when the queue is full
}

// errorFrame is the wire shape of every error. Op, Channel and Ref are set only
// when the error answers a subscribe, unsubscribe or publish frame: Op is
// that frame's type, Channel the channel exactly as the client sent it and Ref
// the ref of a publish (see publishRef), so a client can match the error to the
// request that caused it. All are omitted for BAD_JSON, BAD_TYPE and BAD_FRAME,
// and Channel is omitted when the frame had none or its channel is longer than
// maxChannelNameLen (see sendOpError). Clients ignore unknown fields, so this is
// additive within v1.
type errorFrame struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Op      string `json:"op,omitempty"`
	Channel string `json:"channel,omitempty"`
	Ref     string `json:"ref,omitempty"`
}

// sendError sends an error that answers no particular request (BAD_JSON,
// BAD_TYPE, BAD_FRAME).
func (c *Conn) sendError(code, message string) {
	c.sendErrorFrame(errorFrame{Type: "error", Code: code, Message: message})
}

// sendOpError sends an error answering msg, a subscribe, unsubscribe or
// publish frame. A channel longer than maxChannelNameLen is not echoed. Such
// a name cannot be a real channel, and echoing it let one 64 KiB frame queue
// a 64 KiB error with no rate limit, 64 deep per conn (up to 384 KiB before
// marshalFrame stopped HTML-escaping). With the cap, and maxRefLen for the ref,
// an error frame stays under 1 KiB.
func (c *Conn) sendOpError(msg incoming, code, message string) {
	f := errorFrame{Type: "error", Code: code, Message: message, Op: msg.Type, Ref: msg.publishRef()}
	if len(msg.Channel) <= maxChannelNameLen {
		f.Channel = msg.Channel
	}
	c.sendErrorFrame(f)
}

func (c *Conn) sendErrorFrame(f errorFrame) {
	// An event that finds the queue full closes the conn, and a client may send any
	// number of requests that are refused. So their answers stop once as many frames
	// wait as this conn's own requests can bring it at once: two for a publish, one
	// for a subscribe or unsubscribe. That leaves slots for events.
	if len(c.send.ch) >= 2*c.limits.ConnPublishBurst+c.limits.controlBurst() {
		return
	}
	b := marshalFrame(f)
	c.send.offer(b) // dropped when the queue is full
}

// Send satisfies the registry.Subscriber interface. Delegates to the configured
// backpressure Policy. On ErrSlowConsumer, signals Run to close the conn with
// 1008 (PolicyViolation).
//
// sendMu serializes PolicyDropOldest's non-atomic (try-send / evict /
// try-send) sequence on c.send, so concurrent multi-channel broadcasts each
// evict at most the one message their own insert needs. Every step of that
// sequence is non-blocking, so holding the lock can never stall a
// broadcaster behind a stuck or exited writePump. Under PolicyDisconnect the
// lock matters too: sendQueue.offer checks the byte bound and enqueues in
// two steps, so without it concurrent broadcasts could pass that bound
// together.
func (c *Conn) Send(b []byte) error {
	if c.closed.Load() {
		return ErrSlowConsumer
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	err := c.policy.Apply(c.send, b, nil)
	if errors.Is(err, ErrSlowConsumer) {
		metrics.Dropped.WithLabelValues("slow_consumer").Inc()
		// Non-blocking: if a previous Send already signaled, skip.
		select {
		case c.closeReq <- struct{}{}:
		default:
		}
	}
	return err
}

// Close satisfies the registry.Subscriber interface. Intentionally a no-op:
// the Run loop owns the connection lifecycle and closing c.send here would
// race with writePump.
func (c *Conn) Close() {}
