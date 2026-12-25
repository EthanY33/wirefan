package conn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EthanY33/wirefan/internal/auth"
	"github.com/EthanY33/wirefan/internal/fanout"
	"github.com/EthanY33/wirefan/internal/hub"
	"github.com/EthanY33/wirefan/internal/metrics"
	"github.com/EthanY33/wirefan/internal/ratelimit"
	"github.com/EthanY33/wirefan/internal/registry"
	"github.com/coder/websocket"
	"golang.org/x/time/rate"
)

func newTestConn(t *testing.T, signingSecret string) (*websocket.Conn, string) {
	t.Helper()
	return newTestConnWithCache(t, signingSecret, nil)
}

// newTestConnWithCache is newTestConn with a subscribe-token replay cache
// (nil disables replay protection, as in newTestConn).
func newTestConnWithCache(t *testing.T, signingSecret string, cache *auth.ReplayCache) (*websocket.Conn, string) {
	t.Helper()
	const socketID = "01HTEST"
	rl := ratelimit.New(100, 200, time.Hour)
	t.Cleanup(rl.Close)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_ = Run(ctx, c, socketID, "test-key", Deps{
			Registry:      registry.NewSyncMap(),
			SigningSecret: signingSecret,
			ReplayCache:   cache,
			Fanout:        fanout.NewPerConn(),
			RateLimit:     rl,
			Policy:        PolicyDisconnect{},
			Hub:           hub.New(),
		})
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	wsURL := strings.Replace(srv.URL, "http", "ws", 1)
	c, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(websocket.StatusNormalClosure, "") })
	// Drain the connected hello frame.
	if _, _, err := c.Read(context.Background()); err != nil {
		t.Fatalf("reading hello: %v", err)
	}
	return c, socketID
}

func sendJSON(t *testing.T, c *websocket.Conn, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Write(context.Background(), websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
}

func readJSON(t *testing.T, c *websocket.Conn) map[string]any {
	t.Helper()
	_, raw, err := c.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal %q: %v", raw, err)
	}
	return m
}

func TestSubscribePublicNoToken(t *testing.T) {
	c, _ := newTestConn(t, "test-signing-secret")
	sendJSON(t, c, map[string]any{"type": "subscribe", "channel": "public-room"})
	got := readJSON(t, c)
	if got["type"] != "subscribed" || got["channel"] != "public-room" {
		t.Fatalf("got %+v", got)
	}
}

func TestSubscribePrivateValidHMAC(t *testing.T) {
	const secret = "test-signing-secret"
	c, socketID := newTestConn(t, secret)
	tok, err := auth.SignToken(secret, socketID, "private-x", time.Now().Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	sendJSON(t, c, map[string]any{
		"type":    "subscribe",
		"channel": "private-x",
		"token":   tok,
	})
	got := readJSON(t, c)
	if got["type"] != "subscribed" || got["channel"] != "private-x" {
		t.Fatalf("got %+v", got)
	}
}

func TestSubscribePrivateBadHMAC(t *testing.T) {
	c, _ := newTestConn(t, "test-signing-secret")
	sendJSON(t, c, map[string]any{
		"type":    "subscribe",
		"channel": "private-y",
		"token":   "garbage",
	})
	got := readJSON(t, c)
	if got["type"] != "error" || got["code"] != "AUTH_FAILED" {
		t.Fatalf("expected AUTH_FAILED error frame, got %+v", got)
	}

	// Verify connection is still alive: another Read should time out (no further
	// frame coming) rather than return a close error. The spec mandates that
	// bad-HMAC must NOT close the conn.
	rctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, _, err := c.Read(rctx)
	if err == nil {
		t.Fatalf("expected read timeout after bad-HMAC error frame, got frame")
	}
	// We expect a context deadline (timeout) — NOT a websocket close error.
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded (conn still open), got %v", err)
	}
}

func TestDuplicateSubscribeIdempotent(t *testing.T) {
	c, _ := newTestConn(t, "test-signing-secret")
	sendJSON(t, c, map[string]any{"type": "subscribe", "channel": "public-dup"})
	first := readJSON(t, c)
	if first["type"] != "subscribed" || first["channel"] != "public-dup" {
		t.Fatalf("first ack: %+v", first)
	}
	sendJSON(t, c, map[string]any{"type": "subscribe", "channel": "public-dup"})
	second := readJSON(t, c)
	if second["type"] != "subscribed" || second["channel"] != "public-dup" {
		t.Fatalf("second ack: %+v", second)
	}
}

// TestResubscribeHeldChannelNeedsNoToken is the DB6 regression. Re-subscribing
// to a channel this conn already holds is a no-op that grants nothing new, so
// it must ack without requiring a token and without consuming one. Before the
// fix the token check ran first: a tokenless re-subscribe got AUTH_FAILED and
// a fresh token was burned in the replay cache for nothing.
func TestResubscribeHeldChannelNeedsNoToken(t *testing.T) {
	const secret = "test-signing-secret"
	cache := auth.NewReplayCache()
	c, socketID := newTestConnWithCache(t, secret, cache)
	tok, err := auth.SignToken(secret, socketID, "private-x", time.Now().Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	sendJSON(t, c, map[string]any{"type": "subscribe", "channel": "private-x", "token": tok})
	if got := readJSON(t, c); got["type"] != "subscribed" {
		t.Fatalf("first subscribe: %+v", got)
	}

	sendJSON(t, c, map[string]any{"type": "subscribe", "channel": "private-x"})
	if got := readJSON(t, c); got["type"] != "subscribed" || got["channel"] != "private-x" {
		t.Fatalf("tokenless re-subscribe: want subscribed, got %+v", got)
	}

	fresh, err := auth.SignToken(secret, socketID, "private-x", time.Now().Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	sendJSON(t, c, map[string]any{"type": "subscribe", "channel": "private-x", "token": fresh})
	if got := readJSON(t, c); got["type"] != "subscribed" {
		t.Fatalf("re-subscribe with token: %+v", got)
	}
	if err := auth.VerifyTokenAgainst(secret, socketID, "private-x", fresh, cache); err != nil {
		t.Fatalf("re-subscribe consumed the token: %v", err)
	}
}

func TestLimitChannelsPerConn(t *testing.T) {
	ws, _ := newTestConn(t, "test-secret")
	for i := 0; i < 64; i++ {
		sendJSON(t, ws, map[string]any{"type": "subscribe", "channel": fmt.Sprintf("public-%d", i)})
		if got := readJSON(t, ws); got["type"] != "subscribed" {
			t.Fatalf("subscribe %d: %+v", i, got)
		}
	}
	// 65th: expect a LIMIT_CHANNELS error. The 64 subscribes spent the whole
	// per-conn control burst; wait for a refill so the channel cap, not the
	// rate limit, is what answers.
	time.Sleep(2 * time.Second / defaultConnControlRate)
	sendJSON(t, ws, map[string]any{"type": "subscribe", "channel": "public-overflow"})
	got := readJSON(t, ws)
	if got["type"] != "error" || got["code"] != "LIMIT_CHANNELS" {
		t.Fatalf("expected LIMIT_CHANNELS, got %+v", got)
	}
}

func TestSubscribePresenceRequiresAuth(t *testing.T) {
	c, _ := newTestConn(t, "test-signing-secret")
	sendJSON(t, c, map[string]any{
		"type":    "subscribe",
		"channel": "presence-room",
	})
	got := readJSON(t, c)
	if got["type"] != "error" || got["code"] != "AUTH_FAILED" {
		t.Fatalf("expected AUTH_FAILED for unauthed presence-room, got %+v", got)
	}
}

func TestSubscribePresenceValidHMAC(t *testing.T) {
	const secret = "test-signing-secret"
	c, socketID := newTestConn(t, secret)
	tok, err := auth.SignToken(secret, socketID, "presence-room", time.Now().Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	sendJSON(t, c, map[string]any{
		"type":    "subscribe",
		"channel": "presence-room",
		"token":   tok,
	})
	got := readJSON(t, c)
	if got["type"] != "subscribed" || got["channel"] != "presence-room" {
		t.Fatalf("got %+v", got)
	}
}

func TestSubscribeReservedRejected(t *testing.T) {
	c, _ := newTestConn(t, "test-signing-secret")
	sendJSON(t, c, map[string]any{"type": "subscribe", "channel": "_internal"})
	got := readJSON(t, c)
	if got["type"] != "error" || got["code"] != "RESERVED_CHANNEL" {
		t.Fatalf("expected RESERVED_CHANNEL, got %+v", got)
	}
}

// TestSubscribeStatsChannelAllowed proves the one carve-out from the
// reserved-channel rule: clients may subscribe (read-only) to exactly
// "_wirefan-stats" so the demo's live stat tiles work.
func TestSubscribeStatsChannelAllowed(t *testing.T) {
	c, _ := newTestConn(t, "test-signing-secret")
	sendJSON(t, c, map[string]any{"type": "subscribe", "channel": "_wirefan-stats"})
	got := readJSON(t, c)
	if got["type"] != "subscribed" || got["channel"] != "_wirefan-stats" {
		t.Fatalf("expected subscribed/_wirefan-stats, got %+v", got)
	}
}

// TestPublishStatsChannelRejected proves the carve-out is read-only: a
// client subscribed to "_wirefan-stats" still cannot publish to it.
func TestPublishStatsChannelRejected(t *testing.T) {
	c, _ := newTestConn(t, "test-signing-secret")
	sendJSON(t, c, map[string]any{"type": "subscribe", "channel": "_wirefan-stats"})
	if got := readJSON(t, c); got["type"] != "subscribed" {
		t.Fatalf("subscribe ack: %+v", got)
	}
	sendJSON(t, c, map[string]any{
		"type":    "publish",
		"channel": "_wirefan-stats",
		"data":    map[string]any{"forged": true},
	})
	got := readJSON(t, c)
	if got["type"] != "error" || got["code"] != "RESERVED_CHANNEL" {
		t.Fatalf("expected RESERVED_CHANNEL on publish, got %+v", got)
	}
}

// TestSubscribeOtherReservedStillRejected proves the carve-out is exact:
// every other "_"-prefixed name, including near-misses of the stats
// channel, remains reserved on subscribe.
func TestSubscribeOtherReservedStillRejected(t *testing.T) {
	c, _ := newTestConn(t, "test-signing-secret")
	for _, name := range []string{"_wirefan-stats2", "_wirefan", "_stats", "__wirefan-stats"} {
		sendJSON(t, c, map[string]any{"type": "subscribe", "channel": name})
		got := readJSON(t, c)
		if got["type"] != "error" || got["code"] != "RESERVED_CHANNEL" {
			t.Fatalf("channel %q: expected RESERVED_CHANNEL, got %+v", name, got)
		}
	}
}

// newSharedEnvConns spins up an httptest WS server backed by ONE registry
// + hub + rate limiter so that publishes on one conn fan out to subscribers
// on the other. Each dialed conn gets a unique socket-id ("conn-0", "conn-1",
// ...) and the hello frame is drained before returning.
func newSharedEnvConns(t *testing.T, pol Policy, n int) []*websocket.Conn {
	t.Helper()
	reg := registry.NewSyncMap()
	h := hub.New()
	rl := ratelimit.New(100, 200, time.Hour)
	t.Cleanup(rl.Close)
	fan := fanout.NewPerConn()
	// Server-side conns live until the test ends, not for a fixed time: a
	// slow or loaded runner must not cut a conn off mid-test.
	runCtx, cancelRuns := context.WithCancel(context.Background())
	t.Cleanup(cancelRuns)

	var idCounter int
	var idMu sync.Mutex
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			return
		}
		idMu.Lock()
		sid := fmt.Sprintf("conn-%d", idCounter)
		idCounter++
		idMu.Unlock()
		_ = Run(runCtx, c, sid, "test-key", Deps{
			Registry:      reg,
			SigningSecret: "test-signing-secret",
			Fanout:        fan,
			RateLimit:     rl,
			Policy:        pol,
			Hub:           h,
		})
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	wsURL := strings.Replace(srv.URL, "http", "ws", 1)
	conns := make([]*websocket.Conn, n)
	for i := 0; i < n; i++ {
		c, _, err := websocket.Dial(context.Background(), wsURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Drain hello.
		if _, _, err := c.Read(context.Background()); err != nil {
			t.Fatalf("conn %d hello: %v", i, err)
		}
		conns[i] = c
	}
	t.Cleanup(func() {
		for _, c := range conns {
			_ = c.Close(websocket.StatusNormalClosure, "")
		}
	})
	return conns
}

func TestPublishRoundTrip(t *testing.T) {
	conns := newSharedEnvConns(t, PolicyDisconnect{}, 2)
	pub, sub := conns[0], conns[1]

	// Both conns subscribe to a public channel. Order matters: sub must
	// be subscribed before pub publishes, otherwise the fanout has no
	// subscriber on the other side.
	sendJSON(t, sub, map[string]any{"type": "subscribe", "channel": "public-rt"})
	if got := readJSON(t, sub); got["type"] != "subscribed" {
		t.Fatalf("sub ack: %+v", got)
	}
	sendJSON(t, pub, map[string]any{"type": "subscribe", "channel": "public-rt"})
	if got := readJSON(t, pub); got["type"] != "subscribed" {
		t.Fatalf("pub ack: %+v", got)
	}

	sendJSON(t, pub, map[string]any{
		"type":    "publish",
		"channel": "public-rt",
		"data":    map[string]any{"hello": "world"},
	})

	// Sub should see the event envelope. Pub may also see it (it's
	// subscribed too), but we only assert on sub.
	rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, raw, err := sub.Read(rctx)
	if err != nil {
		t.Fatalf("sub read: %v", err)
	}
	var ev map[string]any
	if err := json.Unmarshal(raw, &ev); err != nil {
		t.Fatalf("sub unmarshal %q: %v", raw, err)
	}
	if ev["type"] != "event" {
		t.Fatalf("type: want event, got %v", ev["type"])
	}
	if ev["channel"] != "public-rt" {
		t.Fatalf("channel: want public-rt, got %v", ev["channel"])
	}
	if _, ok := ev["id"].(string); !ok {
		t.Fatalf("id: want string, got %T %v", ev["id"], ev["id"])
	}
	data, ok := ev["data"].(map[string]any)
	if !ok || data["hello"] != "world" {
		t.Fatalf("data: want {hello:world}, got %v", ev["data"])
	}
}

// TestPublishAck covers the ref of a publish, with which a client asks what became
// of it. An accepted publish gets one published frame with the ref and the id of
// the event, a refused one an error with the ref. Without a ref, or with one that
// does not count, everything is as it was before there was a ref.
func TestPublishAck(t *testing.T) {
	for name, newFanout := range map[string]func() fanout.Fanout{
		"per-conn": fanout.NewPerConn,
		"sharded":  func() fanout.Fanout { return fanout.NewShardedPool(4) },
	} {
		t.Run("accepted/"+name, func(t *testing.T) {
			f := newFanout()
			t.Cleanup(func() { _ = f.Close() })
			d := Deps{
				Registry:      registry.NewSyncMap(),
				SigningSecret: "test-signing-secret",
				Fanout:        f,
				RateLimit:     budget(t, 100),
				Policy:        PolicyDisconnect{},
				Hub:           hub.New(),
			}
			pub, sub := ready(t, dialPipe(t, d)), ready(t, dialPipe(t, d))
			join(t, pub, "public-x")
			join(t, sub, "public-x")

			// received returns the event of a publish and whatever else c gets before
			// the answer to one more request. For the publisher that is all there is,
			// because its requests are answered in order. Only the event can come after
			// that answer: a worker of the sharded pool sends it.
			received := func(c *websocket.Conn) (event map[string]any, others []map[string]any) {
				t.Helper()
				sendJSON(t, c, map[string]any{"type": "unsubscribe", "channel": "public-none"})
				for answered := false; event == nil || !answered; {
					switch got := readJSON(t, c); {
					case got["type"] == "event" && event == nil:
						event = got
					case got["type"] == "unsubscribed" && !answered:
						answered = true
					default:
						others = append(others, got)
					}
				}
				return event, others
			}
			// The publish without a ref comes second. If the first brings the subscriber
			// a frame too many, that one is there before the event of the second.
			for _, ref := range []string{"p-17", ""} {
				msg := map[string]any{"type": "publish", "channel": "public-x", "data": 1}
				if ref != "" {
					msg["ref"] = ref
				}
				sendJSON(t, pub, msg)
				own, acks := received(pub)
				event, others := received(sub)
				if len(others) != 0 {
					t.Errorf("ref %q: the subscriber also got %+v", ref, others)
				}
				if !maps.Equal(own, event) {
					t.Errorf("ref %q: the publisher got the event %+v and the subscriber %+v", ref, own, event)
				}
				var want []map[string]any
				if ref != "" {
					want = []map[string]any{{"type": "published", "channel": "public-x", "ref": ref, "id": event["id"]}}
				}
				if !slices.EqualFunc(acks, want, maps.Equal) {
					t.Errorf("ref %q: the publisher also got %+v, want %+v", ref, acks, want)
				}
			}
		})
	}

	// onX returns a conn on "public-x" that is inside every limit. It has no socket,
	// because handle never touches it. say hands one a message and returns the
	// answers.
	onX := func(t *testing.T) *Conn {
		t.Helper()
		reg := registry.NewSyncMap()
		ch := reg.GetOrCreate("public-x")
		c := &Conn{
			apiKeyID:    "test-key",
			send:        newSendQueue(),
			registry:    reg,
			fanout:      fanout.NewPerConn(),
			rateLimit:   budget(t, 100),
			connRate:    rate.NewLimiter(rate.Inf, 0),
			controlRate: rate.NewLimiter(rate.Inf, 0),
			policy:      PolicyDisconnect{},
			subs:        map[string]*registry.Channel{"public-x": ch},
			limits:      Limits{}.WithDefaults(),
		}
		if err := hub.Subscribe(ch, c, 1); err != nil {
			t.Fatal(err)
		}
		return c
	}
	say := func(t *testing.T, c *Conn, typ, channel string, ref any) (answers []map[string]any) {
		t.Helper()
		msg, err := json.Marshal(map[string]any{"type": typ, "channel": channel, "ref": ref})
		if err != nil {
			t.Fatal(err)
		}
		c.handle(context.Background(), msg)
		for raw := nextFrame(c); raw != nil; raw = nextFrame(c) {
			var answer map[string]any
			if err := json.Unmarshal(raw, &answer); err != nil {
				t.Fatalf("unmarshal %q: %v", raw, err)
			}
			if answer["type"] != "event" && len(raw) > 1024 {
				t.Errorf("a frame that is not an event is %d bytes, over 1 KiB: %s", len(raw), raw)
			}
			answers = append(answers, answer)
		}
		return answers
	}

	no := false
	for _, tc := range []struct {
		code, channel, ref string
		refuse             func(*Conn) // what makes the conn refuse it, if not the channel
	}{
		{"BAD_CHANNEL", "bad\x01name", "p-17", nil},
		// The longest error there is: each of these bytes takes six in JSON, and
		// each of the ref's takes two.
		{"BAD_CHANNEL", strings.Repeat("\x01", 128), strings.Repeat(`"`, 64), nil},
		{"RESERVED_CHANNEL", "_internal", "p-17", nil},
		{"FORBIDDEN_SCOPE", "public-x", "p-17", func(c *Conn) { c.scopes = &auth.Scopes{Publish: &no, ChannelPrefixes: []string{"y"}} }},
		{"NOT_SUBSCRIBED", "public-y", "p-17", nil},
		{"RATE_LIMITED_CONN", "public-x", "p-17", func(c *Conn) { c.connRate, c.controlRate = rate.NewLimiter(0, 0), rate.NewLimiter(0, 0) }},
		{"RATE_LIMITED", "public-x", "p-17", func(c *Conn) { c.rateLimit = budget(t, 0) }},
	} {
		t.Run(fmt.Sprintf("refused/%s/%d-byte channel", tc.code, len(tc.channel)), func(t *testing.T) {
			c := onX(t)
			if tc.refuse != nil {
				tc.refuse(c)
			}
			got := say(t, c, "publish", tc.channel, tc.ref)
			if len(got) != 1 {
				t.Fatalf("a refused publish got %+v, want one error", got)
			}
			wantError(t, got[0], tc.code, "publish", tc.channel)
			if got[0]["ref"] != tc.ref {
				t.Errorf("the refusal has ref %v, want %q", got[0]["ref"], tc.ref)
			}
			// Only a publish has a ref. On the others it is a field that nobody knows.
			for _, typ := range []string{"subscribe", "unsubscribe"} {
				for _, answer := range say(t, c, typ, tc.channel, tc.ref) {
					if ref, ok := answer["ref"]; ok {
						t.Errorf("the answer to %s has ref %v, want none: %+v", typ, ref, answer)
					}
				}
			}
		})
	}

	for _, tc := range []struct {
		name   string
		ref    any
		counts bool
	}{
		{"1 byte", "p", true},
		{"64 bytes", strings.Repeat("\u00e9", 32), true},
		{"65 bytes", strings.Repeat("a", 65), false},
		{"66 bytes in 33 characters", strings.Repeat("\u00e9", 33), false},
		{"empty", "", false},
		{"number", 5, false},
		{"null", nil, false},
		{"object", map[string]any{"id": "p-17"}, false},
		{"control character", "p\n17", false},
		{"DEL", "p\x7f17", false},
	} {
		t.Run("ref/"+tc.name, func(t *testing.T) {
			c := onX(t)
			got := say(t, c, "publish", "public-x", tc.ref)
			if len(got) == 0 || got[0]["type"] != "event" {
				t.Fatalf("the publish got %+v, want its event first", got)
			}
			var want []map[string]any
			if tc.counts {
				want = []map[string]any{{"type": "published", "channel": "public-x", "ref": tc.ref, "id": got[0]["id"]}}
			}
			if !slices.EqualFunc(got[1:], want, maps.Equal) {
				t.Errorf("after the event came %+v, want %+v", got[1:], want)
			}

			refused := say(t, c, "publish", "public-y", tc.ref)
			if len(refused) != 1 {
				t.Fatalf("a refused publish got %+v, want one error", refused)
			}
			wantError(t, refused[0], "NOT_SUBSCRIBED", "publish", "public-y")
			if ref, ok := refused[0]["ref"]; ok != tc.counts || tc.counts && ref != tc.ref {
				t.Errorf("the refusal has ref %v (%t), want it echoed: %t", ref, ok, tc.counts)
			}
		})
	}

	// An answer for which the queue has no room is dropped. It must not disconnect
	// the client, as an event would, nor push out what is already waiting.
	for name, policy := range map[string]Policy{"disconnect": PolicyDisconnect{}, "drop-oldest": PolicyDropOldest{}} {
		for _, tc := range []struct {
			typ, channel string
			event        bool // the request also brings its sender an event, which takes the last slot
		}{
			{"publish", "public-x", true},
			{"publish", "public-y", false}, // refused, so its answer is an error
			{"subscribe", "public-x", false},
			{"unsubscribe", "public-x", false},
		} {
			t.Run("no room/"+name+"/"+tc.typ+" "+tc.channel, func(t *testing.T) {
				c := onX(t)
				c.policy, c.closeReq = policy, make(chan struct{}, 1)
				want := map[any]int{"waiting": sendChanSize}
				if tc.event {
					want = map[any]int{"waiting": sendChanSize - 1, "event": 1}
				}
				for range want["waiting"] {
					c.send.offer([]byte(`{"type":"waiting"}`))
				}
				got := map[any]int{}
				for _, frame := range say(t, c, tc.typ, tc.channel, "p-17") {
					got[frame["type"]]++
				}
				if !maps.Equal(got, want) {
					t.Errorf("the queue held %v, want %v", got, want)
				}
				if len(c.closeReq) != 0 {
					t.Error("the answer disconnects the client")
				}
			})
		}
	}
}

func TestSlowConsumerDisconnects(t *testing.T) {
	conns := newSharedEnvConns(t, PolicyDisconnect{}, 2)
	pub, slow := conns[0], conns[1]

	sendJSON(t, slow, map[string]any{"type": "subscribe", "channel": "public-slow"})
	if got := readJSON(t, slow); got["type"] != "subscribed" {
		t.Fatalf("slow ack: %+v", got)
	}
	sendJSON(t, pub, map[string]any{"type": "subscribe", "channel": "public-slow"})
	if got := readJSON(t, pub); got["type"] != "subscribed" {
		t.Fatalf("pub ack: %+v", got)
	}

	// Slow conn now stops reading. To deterministically trigger
	// ErrSlowConsumer on loopback we need to backpressure TCP, not just
	// fill sendChanSize — loopback's TCP buffer is large enough that
	// small JSON envelopes drain through writePump as fast as Broadcast
	// can enqueue them, leaving c.send momentarily empty between Sends.
	// Use a payload close to the 64 KiB ReadLimit so a handful of frames
	// saturate the kernel's TCP send buffer (~200 KiB on Linux, similar
	// order of magnitude on Windows). With writePump blocked on Write,
	// c.send fills. Frames this size pass sendQueueBytes long before
	// sendChanSize, so the queue stops at sendUnmeteredFrames (64, where
	// it always did) and the next Send returns ErrSlowConsumer.
	bigPayload := strings.Repeat("x", 50_000)
	// pub is subscribed to the channel it publishes on, so it receives its
	// own echoes. Drain them so the publisher is not itself a stalled
	// subscriber; only slow is meant to stop reading.
	pub.SetReadLimit(1 << 20)
	go func() {
		for {
			if _, _, err := pub.Read(context.Background()); err != nil {
				return
			}
		}
	}()
	for i := 0; i < 90; i++ {
		b, err := json.Marshal(map[string]any{
			"type":    "publish",
			"channel": "public-slow",
			"data":    map[string]any{"i": i, "blob": bigPayload},
		})
		if err != nil {
			t.Fatal(err)
		}
		wctx, wcancel := context.WithTimeout(context.Background(), 30*time.Second)
		err = pub.Write(wctx, websocket.MessageText, b)
		wcancel()
		if err != nil {
			t.Fatalf("publish %d: %v", i, err)
		}
	}

	// Read from slow until the server closes the conn. Raise the client
	// read limit above coder/websocket's 32 KiB default so the big
	// payloads queued in the TCP buffer before the slow-consumer signal
	// don't surface as "message too big" — we only care about the close.
	//
	// We assert the BEHAVIOR (slow consumer is disconnected within the
	// deadline), not the wire-format detail (close code 1008). The 1008
	// frame can only be delivered when ws.Close can acquire the writer
	// mutex — but on a fully-stuck slow consumer the writePump holds
	// that mutex inside a blocked TCP Write. The kernel's loopback TCP
	// buffer size determines whether writePump is stuck mid-frame or
	// between frames when the signal fires, and that buffer differs
	// across platforms (Windows ~1 MiB, Linux ~200 KiB). The protocol
	// contract is "best-effort 1008"; the disconnect itself is the
	// load-bearing guarantee.
	slow.SetReadLimit(1 << 20)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for slow-consumer close")
		}
		rctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		_, _, err := slow.Read(rctx)
		cancel()
		if err == nil {
			continue // got an event frame, keep waiting for the close
		}
		if errors.Is(err, context.DeadlineExceeded) {
			continue
		}
		// Any non-deadline error means the conn is closed — slow-consumer
		// disconnect successful. CloseStatus may return 1008 (clean) or -1
		// (abnormal); both indicate the server severed the conn.
		return
	}
}

// dialPipe connects a client to a Run with the deps d over a pipe in memory. A
// pipe has no buffer, so the server can write no more than the client reads: a
// client that stops reading stops the server at once, and on every machine at
// the same byte.
func dialPipe(t *testing.T, d Deps) *websocket.Conn {
	t.Helper()
	accept := roundTripper(func(r *http.Request) (*http.Response, error) {
		client, server := net.Pipe()
		w := pipeResponse{httptest.NewRecorder(), server}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return nil, err
		}
		go func() { _ = Run(context.Background(), c, "01HTEST", "test-key", d) }()
		resp := w.Result()
		resp.Body = client
		return resp, nil
	})
	c, _, err := websocket.Dial(context.Background(), "ws://pipe", &websocket.DialOptions{HTTPClient: &http.Client{Transport: accept}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	return c
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestDropPoliciesKeepSlowReaderConnected is TestSlowConsumerDisconnects under
// the two policies that drop messages instead. A subscriber stops reading in the
// middle of the first of 90 events and goes on after the last. It must still be
// connected, get the 64 events its queue had room for, in order, and then new
// ones, and the counter must have gone up by exactly what it missed.
func TestDropPoliciesKeepSlowReaderConnected(t *testing.T) {
	const events = 90
	for _, tc := range []struct {
		policy Policy
		reason string
		queued int // the first of the 64 events that were kept for it
	}{
		{PolicyDropOldest{}, "drop_oldest", events - sendUnmeteredFrames + 1},
		{PolicyDropNewest{}, "drop_newest", 2},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			waitNoConns(t) // one of an earlier test could still count a drop
			// However slow the machine is, only the policy may act here.
			setWriteDeadline(t, time.Hour)
			setKeepalive(t, time.Hour, time.Hour)
			rl := ratelimit.New(100, 200, time.Hour)
			t.Cleanup(rl.Close)
			deps := Deps{
				Registry:      registry.NewSyncMap(),
				SigningSecret: "test-signing-secret",
				Fanout:        fanout.NewPerConn(),
				RateLimit:     rl,
				Policy:        tc.policy,
				Hub:           hub.New(),
			}
			sub, pub := ready(t, dialPipe(t, deps)), ready(t, dialPipe(t, deps))
			join(t, sub, "public-x")
			join(t, pub, "public-x")

			// publish returns once the publisher has read its own copy of event n.
			padding := strings.Repeat("x", 50_000)
			publish := func(n int) {
				t.Helper()
				sendJSON(t, pub, map[string]any{"type": "publish", "channel": "public-x", "data": map[string]any{"n": n, "padding": padding}})
				if got := readJSON(t, pub); got["type"] != "event" {
					t.Fatalf("publish %d: got a %v frame, want an event", n, got["type"])
				}
			}
			// next waits for the start of the subscriber's next message, and number
			// reads the rest of it.
			next := func() io.Reader {
				t.Helper()
				_, r, err := sub.Reader(context.Background())
				if err != nil {
					t.Fatalf("the subscriber lost its connection: %v", err)
				}
				return r
			}
			number := func(r io.Reader) int {
				t.Helper()
				var event struct{ Data struct{ N int } }
				raw, err := io.ReadAll(r)
				if err == nil {
					err = json.Unmarshal(raw, &event)
				}
				if err != nil {
					t.Fatalf("reading an event: %v", err)
				}
				return event.Data.N
			}

			var first io.Reader
			dropped := raised(t, metrics.Dropped, func() {
				publish(1)
				// The start of it is here, so writePump has taken it from the queue and
				// cannot finish it. Everything after it has to queue.
				first = next()
				for n := 2; n <= events; n++ {
					publish(n)
				}
				// readPump takes one message at a time, so by the time this is answered
				// every event has been offered to the subscriber as well.
				ask(t, pub, "unsubscribe", "public-none")
			})
			if want := (map[string]float64{"reason=" + tc.reason: events - 1 - sendUnmeteredFrames}); !maps.Equal(dropped, want) {
				t.Fatalf("the drop counter rose by %v, want %v", dropped, want)
			}

			got, want := []int{number(first)}, []int{1}
			for i := 0; i < sendUnmeteredFrames; i++ {
				got, want = append(got, number(next())), append(want, tc.queued+i)
			}
			publish(events + 1)
			got, want = append(got, number(next())), append(want, events+1)
			if !slices.Equal(got, want) {
				t.Errorf("the subscriber got the events %v, want %v", got, want)
			}
		})
	}
}

// TestDropPoliciesKeepLittleInSocket: what the kernel has taken for a client can
// no longer be dropped, and a ping waits behind it. On Linux that was almost 2 MB
// here, and a client that read less than about 250 KB/s was disconnected for a late
// pong. The subscriber reads nothing, so an event that was not dropped is in its
// queue or in the kernel.
func TestDropPoliciesKeepLittleInSocket(t *testing.T) {
	const events, size = 100, 50_000
	for reason, policy := range map[string]Policy{"drop_oldest": PolicyDropOldest{}, "drop_newest": PolicyDropNewest{}} {
		t.Run(reason, func(t *testing.T) {
			waitNoConns(t) // one of an earlier test could still count a drop
			// However slow the machine is, only the policy may act here.
			setWriteDeadline(t, time.Hour)
			setKeepalive(t, time.Hour, time.Hour)
			wsURL := serveSharedRun(t, policy)
			sub, pub := dialReady(t, wsURL), dialReady(t, wsURL)
			join(t, sub, "public-x")
			join(t, pub, "public-x")

			dropped := raised(t, metrics.Dropped, func() {
				event := map[string]any{"type": "publish", "channel": "public-x", "data": strings.Repeat("x", size)}
				for i := 0; i < events; i++ {
					sendJSON(t, pub, event)
					if got := readJSON(t, pub); got["type"] != "event" {
						t.Fatalf("publish %d: got a %v frame, want an event", i, got["type"])
					}
				}
				// As above: once this is answered, every event has been offered to the
				// subscriber as well.
				ask(t, pub, "unsubscribe", "public-none")
			})
			inKernel := events - sendUnmeteredFrames - int(dropped["reason="+reason])
			if inKernel*size > 1<<20 {
				t.Errorf("the kernel took %d events of %d bytes for a client that reads nothing, want at most 1 MiB", inKernel, size)
			}
		})
	}
}

// bufferSpy is a TCP connection that reports the send buffer it is asked for.
type bufferSpy struct {
	*net.TCPConn
	asked chan int
}

func (s bufferSpy) SetWriteBuffer(n int) error {
	s.asked <- n
	return s.TCPConn.SetWriteBuffer(n)
}

// TestOnlyDropPoliciesShrinkSocketBuffer: with PolicyDisconnect a large kernel
// buffer keeps a client that reads connected through a burst, so Run may ask for
// a small one only under the policies that drop messages.
func TestOnlyDropPoliciesShrinkSocketBuffer(t *testing.T) {
	for _, tc := range []struct {
		policy Policy
		want   []int
	}{
		{PolicyDisconnect{}, nil},
		{PolicyDropOldest{}, []int{dropSocketBuffer}},
		{PolicyDropNewest{}, []int{dropSocketBuffer}},
	} {
		t.Run(fmt.Sprintf("%T", tc.policy), func(t *testing.T) {
			rl := ratelimit.New(100, 200, time.Hour)
			t.Cleanup(rl.Close)
			asked := make(chan int, 8)
			srv := httptest.NewUnstartedServer(websocketHandlerCtx(func(ctx context.Context, c *websocket.Conn) {
				_ = Run(ctx, c, "01HTEST", "test-key", Deps{
					Registry:      registry.NewSyncMap(),
					SigningSecret: "test-signing-secret",
					Fanout:        fanout.NewPerConn(),
					RateLimit:     rl,
					Policy:        tc.policy,
					Hub:           hub.New(),
				})
			}))
			srv.Config.ConnContext = func(ctx context.Context, nc net.Conn) context.Context {
				return WithNetConn(ctx, bufferSpy{nc.(*net.TCPConn), asked})
			}
			srv.Start()
			t.Cleanup(srv.Close)

			// Run sets the buffer before it sends the hello that dialReady reads.
			dialReady(t, strings.Replace(srv.URL, "http", "ws", 1))
			var got []int
			for len(asked) > 0 {
				got = append(got, <-asked)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("Run asked for the send buffers %v, want %v", got, tc.want)
			}
		})
	}
}

// TestAdmittedBurstKeepsReadersConnected is the regression for a send queue
// smaller than the publish burst. The queue held 64 frames while a fresh conn
// may publish 100 at once, and readPump handles a burst that is already in
// its socket buffer without yielding: every event was queued for every
// subscriber before any writePump ran, the 65th Send overflowed, and conns
// that were reading the whole time were closed with 1008 as slow consumers.
// A burst the rate limits admit must reach every reader and close none.
func TestAdmittedBurstKeepsReadersConnected(t *testing.T) {
	// One P, as on a 1 vCPU host, so the publisher's readPump runs the
	// whole burst before a writePump gets a turn.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	const subscribers = 20
	const burst = defaultConnPublishBurst
	conns := newSharedEnvConns(t, PolicyDisconnect{}, subscribers+1)
	for i, c := range conns {
		sendJSON(t, c, map[string]any{"type": "subscribe", "channel": "public-burst"})
		if got := readJSON(t, c); got["type"] != "subscribed" {
			t.Fatalf("conn %d ack: %+v", i, got)
		}
	}

	// Every conn, the publisher included, reads as fast as frames arrive.
	type result struct {
		events int
		err    error
	}
	results := make(chan result, len(conns))
	for _, c := range conns {
		go func(c *websocket.Conn) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			n := 0
			for n < burst {
				_, raw, err := c.Read(ctx)
				if err != nil {
					results <- result{n, err}
					return
				}
				if bytes.Contains(raw, []byte(`"type":"event"`)) {
					n++
				}
			}
			results <- result{n, nil}
		}(c)
	}

	// The whole per-conn publish burst, back to back.
	pub := conns[subscribers]
	frame := []byte(`{"type":"publish","channel":"public-burst","data":"xxxxxxxxxxxxxxxxxxxx"}`)
	for i := 0; i < burst; i++ {
		if err := pub.Write(context.Background(), websocket.MessageText, frame); err != nil {
			t.Fatalf("publish %d: %v", i, err)
		}
	}

	lost := 0
	for range conns {
		if r := <-results; r.err != nil {
			lost++
			t.Logf("a reading conn got %d of %d events, then: %v (close status %d, deadline hit: %v)",
				r.events, burst, r.err, websocket.CloseStatus(r.err), errors.Is(r.err, context.DeadlineExceeded))
		}
	}
	if lost != 0 {
		t.Fatalf("%d of %d reading conns did not get a burst the rate limits admit", lost, len(conns))
	}
}

// countTypes reads frames off c until done has seen enough of them and returns how
// many came of each type. The deadline only ends a test that has already failed.
func countTypes(t *testing.T, c *websocket.Conn, done func(got map[string]int) bool) map[string]int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	got := map[string]int{}
	for !done(got) {
		_, raw, err := c.Read(ctx)
		var frame struct{ Type string }
		if err == nil {
			err = json.Unmarshal(raw, &frame)
		}
		if err != nil {
			t.Errorf("after the frames %v: %v", got, err)
			return got
		}
		got[frame.Type]++
	}
	return got
}

// TestAdmittedBurstWithAcksKeepsPublisherConnected: with a ref, every publish of a
// conn brings it two frames, the event and the ack. One that is reading must get
// all of them, and the events of everybody else on its key, and stay connected.
func TestAdmittedBurstWithAcksKeepsPublisherConnected(t *testing.T) {
	// One P, as in TestAdmittedBurstKeepsReadersConnected.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	const own, others = defaultConnPublishBurst, 90
	conns := newSharedEnvConns(t, PolicyDisconnect{}, 2)
	pub, other := conns[0], conns[1]
	join(t, pub, "public-burst")
	join(t, other, "public-burst")

	// Each conn sends n publishes and one more request, whose answer comes after
	// every ack, and reads as fast as frames arrive.
	burst := func(c *websocket.Conn, n int, publish string) (got map[string]int) {
		var writing sync.WaitGroup
		writing.Go(func() {
			for i := 0; i <= n; i++ {
				msg := publish
				if i == n {
					msg = `{"type":"unsubscribe","channel":"public-none"}`
				}
				if err := c.Write(context.Background(), websocket.MessageText, []byte(msg)); err != nil {
					t.Errorf("request %d: %v", i, err)
					return
				}
			}
		})
		defer writing.Wait()
		return countTypes(t, c, func(got map[string]int) bool { return got["event"] == own+others && got["unsubscribed"] == 1 })
	}
	var running sync.WaitGroup
	running.Go(func() { burst(other, others, `{"type":"publish","channel":"public-burst","data":1}`) })
	got := burst(pub, own, `{"type":"publish","channel":"public-burst","data":1,"ref":"p-17"}`)
	running.Wait()
	if want := (map[string]int{"event": own + others, "published": own, "unsubscribed": 1}); !maps.Equal(got, want) {
		t.Errorf("the publisher got %v, want %v", got, want)
	}
	if got := ask(t, pub, "unsubscribe", "public-none"); got["type"] != "unsubscribed" {
		t.Errorf("after the burst the publisher got %+v, want the answer to its next request", got)
	}
}

// TestAdmittedLargeFrameBurstKeepsReadersConnected is the regression for a
// burst the rate limits admit that totals more than sendQueueBytes. One conn
// writes its whole publish burst (100 frames of 16,000 bytes, about 1.5 MiB)
// in a single TCP write, so readPump has every frame in its socket buffer. It
// used to queue all of them for every subscriber before a writePump got a
// turn, the byte bound refused the tail, and subscribers that were reading
// the whole time were closed as slow consumers. readPump now yields after
// each admitted publish, so no reader may be closed.
func TestAdmittedLargeFrameBurstKeepsReadersConnected(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	const subscribers = 20
	const burst = defaultConnPublishBurst
	const payload = 16_000
	wsURL := serveSharedRun(t, PolicyDisconnect{})

	type result struct {
		events int
		err    error
	}
	results := make(chan result, subscribers)
	for i := 0; i < subscribers; i++ {
		c := dialWS(t, wsURL)
		c.SetReadLimit(1 << 20)
		if _, _, err := c.Read(context.Background()); err != nil {
			t.Fatalf("hello: %v", err)
		}
		sendJSON(t, c, map[string]any{"type": "subscribe", "channel": "public-big"})
		if got := readJSON(t, c); got["type"] != "subscribed" {
			t.Fatalf("ack: %+v", got)
		}
		go func(c *websocket.Conn) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			n := 0
			for n < burst {
				_, raw, err := c.Read(ctx)
				if err != nil {
					results <- result{n, err}
					return
				}
				// marshalFrame sorts keys, so "type" comes last.
				if bytes.HasSuffix(raw, []byte(`"type":"event"}`)) {
					n++
				}
			}
			results <- result{n, nil}
		}(c)
	}

	// The publisher is raw so the whole burst can go out in one write. It
	// is subscribed too (a publish needs that) and keeps reading its own
	// echoes and answering pings.
	nc, br := rawDial(t, wsURL)
	rawSubscribe(t, nc, br, "public-big")
	go func() {
		for {
			op, p, err := readRawFrame(br)
			if err != nil {
				return
			}
			if op == 0x9 {
				_ = writeRawFrame(nc, 0xA, p)
			}
		}
	}()
	frame := []byte(`{"type":"publish","channel":"public-big","data":"` + strings.Repeat("x", payload) + `"}`)
	var all bytes.Buffer
	for i := 0; i < burst; i++ {
		if err := writeRawFrame(&all, 0x1, frame); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := nc.Write(all.Bytes()); err != nil {
		t.Fatalf("burst write: %v", err)
	}

	lost := 0
	for i := 0; i < subscribers; i++ {
		if r := <-results; r.err != nil {
			lost++
			t.Logf("a reading conn got %d of %d events, then: %v (close status %d, deadline hit: %v)",
				r.events, burst, r.err, websocket.CloseStatus(r.err), errors.Is(r.err, context.DeadlineExceeded))
		}
	}
	if lost != 0 {
		t.Fatalf("%d of %d reading conns were cut off by one conn's admitted burst of %d frames of %d bytes",
			lost, subscribers, burst, payload)
	}
}

// TestRefusalsLeaveRoomForEvents: an event that finds the send queue full closes
// the conn, so the answers to refused requests must not fill it. They did when a
// client sent more at once than the server lets through: the next publish that was
// let through closed it with 1008, although it was reading. There is no writePump
// here, so what handle queues stays there, as in a burst that is handled in one
// run. By default the answers may take 264 slots, as many as the frames that a
// conn's own requests can bring it at once, and the other 56 are left for events.
func TestRefusalsLeaveRoomForEvents(t *testing.T) {
	const refused, answers, events = 300, 264, 56
	const publish = `{"type":"publish","channel":"public-x","data":1}`
	for _, tc := range []struct {
		code, frame string
		conn, key   int                // publishes that each limit lets through
		counted     map[string]float64 // what the refusals add to wirefan_rate_limited_total
	}{
		{"RATE_LIMITED_CONN", publish, 0, refused, map[string]float64{"op=publish,scope=conn": refused}},
		{"RATE_LIMITED", publish, refused, 0, map[string]float64{"op=publish,scope=key": refused}},
		{"NOT_SUBSCRIBED", `{"type":"publish","channel":"public-other","data":1}`, refused, refused, nil},
		{"BAD_CHANNEL", `{"type":"publish","channel":"","data":1}`, refused, refused, nil},
		{"BAD_JSON", `{`, refused, refused, nil},
	} {
		t.Run(tc.code, func(t *testing.T) {
			ch := registry.NewSyncMap().GetOrCreate("public-x")
			c := &Conn{
				send:      newSendQueue(),
				fanout:    fanout.NewPerConn(),
				rateLimit: budget(t, tc.key),
				connRate:  rate.NewLimiter(0, tc.conn),
				policy:    PolicyDisconnect{},
				closeReq:  make(chan struct{}, 1),
				subs:      map[string]*registry.Channel{"public-x": ch},
				limits:    Limits{}.WithDefaults(),
			}
			if err := hub.Subscribe(ch, c, 1); err != nil {
				t.Fatal(err)
			}
			send := func(frame string, times int) {
				for i := 0; i < times; i++ {
					c.handle(context.Background(), []byte(frame))
				}
			}

			counted := raised(t, metrics.RateLimited, func() { send(tc.frame, refused) })
			if !maps.Equal(counted, tc.counted) {
				t.Errorf("%d refusals were counted as %v, want %v", refused, counted, tc.counted)
			}
			if n := len(c.send.ch); n != answers {
				t.Errorf("%d answers are waiting, want %d", n, answers)
			}
			// Now the limits let publishes through again.
			c.connRate, c.rateLimit = rate.NewLimiter(0, events), budget(t, events)
			send(publish, events)
			if len(c.closeReq) != 0 {
				t.Errorf("the conn was closed as a slow consumer during the next %d events", events)
			}
			if first := nextFrame(c); !bytes.Contains(first, []byte(`"code":"`+tc.code+`"`)) {
				t.Errorf("the first answer is %s, want %s", first, tc.code)
			}
		})
	}
}

// wakeFanout stands in for the subscribers' writePumps: each Broadcast makes
// one parked goroutine runnable, as a Send to an idle conn does.
type wakeFanout struct{ wake chan struct{} }

func (f wakeFanout) Broadcast(context.Context, *registry.Channel, []byte) {
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

func (wakeFanout) Close() error { return nil }

// TestPublishYieldsBetweenFrames pins the yield in handlePublish without
// sockets, so it fails without the yield on every OS. On one P the frames of
// a burst are handled back to back; a goroutine a publish made runnable (a
// subscriber's writePump in production) only runs between two frames if
// handlePublish yields.
func TestPublishYieldsBetweenFrames(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	const burst = defaultConnPublishBurst
	rl := ratelimit.New(100, 200, time.Hour)
	t.Cleanup(rl.Close)
	fan := wakeFanout{wake: make(chan struct{}, 1)}
	c := &Conn{
		apiKeyID:  "test-key",
		send:      newSendQueue(),
		fanout:    fan,
		rateLimit: rl,
		connRate:  rate.NewLimiter(rate.Limit(defaultConnPublishRate), defaultConnPublishBurst),
		policy:    PolicyDisconnect{},
		subs:      map[string]*registry.Channel{"public-yield": registry.NewSyncMap().GetOrCreate("public-yield")},
	}

	var ran atomic.Int64
	parked := make(chan struct{})
	go func() {
		close(parked)
		for range fan.wake {
			ran.Add(1)
		}
	}()
	<-parked
	t.Cleanup(func() { close(fan.wake) })

	frame := []byte(`{"type":"publish","channel":"public-yield","data":1}`)
	for i := 0; i < burst; i++ {
		c.handle(context.Background(), frame)
	}
	// Read before anything here can block. The scheduler takes a goroutine
	// from the global queue first now and then, which can cost a wake-up,
	// so the bound is loose. Without the yield the count is 0.
	if got := ran.Load(); got < burst/2 {
		t.Fatalf("a goroutine made runnable by each publish ran %d times during a burst of %d; handlePublish must yield after each admitted publish", got, burst)
	}
	if n := len(c.send.ch); n != 0 {
		t.Fatalf("%d error frames queued; every publish should have been admitted", n)
	}
}

// TestSpammingConnCannotStarveKey is the G4 regression. Every conn on an API
// key shares one per-key bucket, and the per-conn publish limit used to be
// charged only after it (control ops had no per-conn limit at all). One
// socket could therefore burn the whole key budget with junk unsubscribes,
// or with publishes its own per-conn limit then rejected, and lock every
// other client on the key out. Per-conn limits now come first, so a
// spammer hits RATE_LIMITED_CONN and the key keeps budget for others.
func TestSpammingConnCannotStarveKey(t *testing.T) {
	for _, op := range []string{"unsubscribe", "publish"} {
		t.Run(op, func(t *testing.T) {
			conns := newSharedEnvConns(t, PolicyDisconnect{}, 2)
			spam, victim := conns[0], conns[1]
			if op == "publish" {
				sendJSON(t, spam, map[string]any{"type": "subscribe", "channel": "public-spam"})
				if got := readJSON(t, spam); got["type"] != "subscribed" {
					t.Fatalf("spam subscribe: %+v", got)
				}
			}

			// Well past the per-key burst (200). One reply per frame: an
			// ack, the spammer's own event, or an error.
			codes := map[string]int{}
			for i := 0; i < 400; i++ {
				switch op {
				case "unsubscribe":
					sendJSON(t, spam, map[string]any{"type": "unsubscribe", "channel": "public-never-held"})
				case "publish":
					sendJSON(t, spam, map[string]any{"type": "publish", "channel": "public-spam", "data": i})
				}
				if got := readJSON(t, spam); got["type"] == "error" {
					codes[got["code"].(string)]++
				}
			}
			if codes["RATE_LIMITED_CONN"] == 0 {
				t.Fatalf("spammer never hit its per-conn limit: %v", codes)
			}
			if codes["RATE_LIMITED"] != 0 {
				t.Fatalf("spammer drained the shared per-key bucket: %v", codes)
			}

			sendJSON(t, victim, map[string]any{"type": "subscribe", "channel": "public-victim"})
			if got := readJSON(t, victim); got["type"] != "subscribed" {
				t.Fatalf("second conn on the key was starved: %+v", got)
			}
		})
	}
}

// addressRefusal is the message for a request refused because its client
// address has used up what it may take of the API key's budget.
const addressRefusal = "too many requests from this address for this API key"

// budget returns a limiter that gives every bucket n requests and never
// refills it, so what gets through does not depend on how fast a test runs.
func budget(t *testing.T, n int) *ratelimit.Limiter {
	t.Helper()
	l := ratelimit.New(0, n, time.Hour)
	t.Cleanup(l.Close)
	return l
}

// serveByAddress serves conns that share one registry and hub and the two
// given limits, as the conns of one server do. The returned func dials one as
// a client at address that uses apiKey, and reads its hello.
func serveByAddress(t *testing.T, keyLimit, keyIPLimit *ratelimit.Limiter) func(apiKey, address string) *websocket.Conn {
	t.Helper()
	reg := registry.NewSyncMap()
	h := hub.New()
	fan := fanout.NewPerConn()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		client := r.URL.Query()
		_ = Run(r.Context(), c, "01HTEST", client.Get("key"), Deps{
			Registry:      reg,
			SigningSecret: "test-signing-secret",
			Fanout:        fan,
			RateLimit:     keyLimit,
			KeyIPLimit:    keyIPLimit,
			IPKey:         client.Get("address"),
			Policy:        PolicyDisconnect{},
			Hub:           h,
		})
	}))
	t.Cleanup(srv.Close)
	return func(apiKey, address string) *websocket.Conn {
		t.Helper()
		client := url.Values{"key": {apiKey}, "address": {address}}
		c := dialWS(t, strings.Replace(srv.URL, "http", "ws", 1)+"?"+client.Encode())
		if got := readJSON(t, c); got["type"] != "connected" {
			t.Fatalf("hello: %+v", got)
		}
		return c
	}
}

// TestOneAddressCannotStarveSharedKey covers an API key that many people use,
// such as the demo's. The per-conn limits keep one socket from using up the
// key's budget (TestSpammingConnCannotStarveKey), but one visitor with two
// sockets still could, and then nobody else on the key could even subscribe.
// With the per-address limit on, that visitor runs out alone. The same traffic
// with the limit off, which is the default, gets everyone refused, so it is
// enough to do the harm.
func TestOneAddressCannotStarveSharedKey(t *testing.T) {
	const keyBudget, addressBudget = 40, 10
	for _, tc := range []struct {
		name       string
		perAddress *ratelimit.Limiter
		through    int      // how many of the flood's requests are let through
		refusals   []string // the messages the rest of them get, sorted
	}{
		{"limit on", budget(t, addressBudget), addressBudget, []string{addressRefusal}},
		{"limit off", nil, keyBudget, []string{"too many control ops", "too many publishes for this API key"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dial := serveByAddress(t, budget(t, keyBudget), tc.perAddress)

			// One visitor with two sockets, each inside its own limits: one
			// publishes, the other unsubscribes. Every frame gets one reply.
			pub, ctl := dial("shared-key", "203.0.113.5"), dial("shared-key", "203.0.113.5")
			sendJSON(t, pub, map[string]any{"type": "subscribe", "channel": "public-flood"})
			if got := readJSON(t, pub); got["type"] != "subscribed" {
				t.Fatalf("the flooding visitor's subscribe: %+v", got)
			}
			through, refusals := 1, map[string]bool{}
			for i := 0; i < 30; i++ {
				sendJSON(t, pub, map[string]any{"type": "publish", "channel": "public-flood", "data": i})
				sendJSON(t, ctl, map[string]any{"type": "unsubscribe", "channel": "public-never-held"})
				for _, c := range []*websocket.Conn{pub, ctl} {
					got := readJSON(t, c)
					if got["type"] != "error" {
						through++
						continue
					}
					if got["code"] != "RATE_LIMITED" {
						t.Fatalf("want RATE_LIMITED, got %+v", got)
					}
					refusals[got["message"].(string)] = true
				}
			}
			if through != tc.through {
				t.Errorf("%d of the flood's requests got through, want %d", through, tc.through)
			}
			if got := slices.Sorted(maps.Keys(refusals)); !slices.Equal(got, tc.refusals) {
				t.Errorf("the rest were refused with %q, want %q", got, tc.refusals)
			}

			// Another visitor on the same key.
			other := dial("shared-key", "203.0.113.6")
			sendJSON(t, other, map[string]any{"type": "subscribe", "channel": "public-other"})
			got := readJSON(t, other)
			if tc.perAddress == nil {
				wantError(t, got, "RATE_LIMITED", "subscribe", "public-other")
				return
			}
			if got["type"] != "subscribed" {
				t.Fatalf("another visitor's subscribe: %+v", got)
			}
			sendJSON(t, other, map[string]any{"type": "publish", "channel": "public-other", "data": 1})
			if got := readJSON(t, other); got["type"] != "event" {
				t.Fatalf("another visitor's publish: %+v", got)
			}

			// The limit is per key, so the first address can still use another.
			elsewhere := dial("another-key", "203.0.113.5")
			sendJSON(t, elsewhere, map[string]any{"type": "subscribe", "channel": "public-elsewhere"})
			if got := readJSON(t, elsewhere); got["type"] != "subscribed" {
				t.Fatalf("the same address on another key: %+v", got)
			}
		})
	}
}

// TestAddressRefusalSpendsNoKeyBudget: a request refused for its address must
// not come out of the key's budget as well. If it did, one address could still
// use up the key's budget with requests that are all refused.
func TestAddressRefusalSpendsNoKeyBudget(t *testing.T) {
	const keyBudget, addressBudget = 40, 10
	for _, op := range []string{"publish", "unsubscribe"} {
		t.Run(op, func(t *testing.T) {
			key := budget(t, keyBudget)
			c := serveByAddress(t, key, budget(t, addressBudget))("test-key", "203.0.113.5")
			sendJSON(t, c, map[string]any{"type": "subscribe", "channel": "public-x"})
			if got := readJSON(t, c); got["type"] != "subscribed" {
				t.Fatalf("subscribe: %+v", got)
			}

			// More than the key's whole budget, and inside the per-conn limits.
			refused := 0
			for i := 0; i < 60; i++ {
				sendJSON(t, c, map[string]any{"type": op, "channel": "public-x", "data": i})
				if got := readJSON(t, c); got["type"] == "error" {
					refused++
				}
			}
			if want := 60 - (addressBudget - 1); refused != want {
				t.Errorf("%d of 60 requests refused, want %d", refused, want)
			}

			left := 0
			for key.Allow("test-key") {
				left++
			}
			if want := keyBudget - addressBudget; left != want {
				t.Errorf("the key has %d requests left, want %d: only those let through may use its budget", left, want)
			}
		})
	}
}

// TestScopes covers a conn whose API key may not do everything. What the key's
// scopes forbid gets FORBIDDEN_SCOPE, whether or not the conn is on the channel
// or has a token for it.
func TestScopes(t *testing.T) {
	no := false
	deps := func(scopes *auth.Scopes, requests int) Deps {
		return Deps{
			Scopes:        scopes,
			Registry:      registry.NewSyncMap(),
			SigningSecret: "test-signing-secret",
			Fanout:        fanout.NewPerConn(),
			RateLimit:     budget(t, requests),
			KeyIPLimit:    budget(t, requests),
			Policy:        PolicyDisconnect{},
			Hub:           hub.New(),
		}
	}

	t.Run("listen-only", func(t *testing.T) {
		c := ready(t, dialPipe(t, deps(&auth.Scopes{Publish: &no}, 100)))
		join(t, c, "public-x")
		wantError(t, ask(t, c, "publish", "public-x"), "FORBIDDEN_SCOPE", "publish", "public-x")
		wantError(t, ask(t, c, "publish", "public-never-held"), "FORBIDDEN_SCOPE", "publish", "public-never-held")
		wantError(t, ask(t, c, "publish", "_wirefan-stats"), "RESERVED_CHANNEL", "publish", "_wirefan-stats")
	})

	t.Run("prefixes", func(t *testing.T) {
		c := ready(t, dialPipe(t, deps(&auth.Scopes{ChannelPrefixes: []string{"public-news-", "private-news-"}}, 100)))
		join(t, c, "public-news-eu")
		if got := ask(t, c, "publish", "public-news-eu"); got["type"] != "event" {
			t.Errorf("publish inside the prefixes: got %+v, want an event", got)
		}
		join(t, c, "_wirefan-stats")
		for _, channel := range []string{"public-newsletter", "Public-news-eu", "private-room"} {
			for _, typ := range []string{"subscribe", "publish"} {
				wantError(t, ask(t, c, typ, channel), "FORBIDDEN_SCOPE", typ, channel)
			}
			if got := ask(t, c, "unsubscribe", channel); got["type"] != "unsubscribed" {
				t.Errorf("unsubscribe from %s: got %+v, want an ack", channel, got)
			}
		}
		wantError(t, ask(t, c, "subscribe", "_internal"), "RESERVED_CHANNEL", "subscribe", "_internal")
		// Being allowed to use a private channel is not a token for it.
		wantError(t, ask(t, c, "subscribe", "private-news-eu"), "AUTH_FAILED", "subscribe", "private-news-eu")
	})

	// A page that keeps trying must not use up what everyone on its key shares,
	// nor its own limits. Room for exactly the three requests that are allowed.
	t.Run("a refusal spends no budget", func(t *testing.T) {
		d := deps(&auth.Scopes{Publish: &no, ChannelPrefixes: []string{"public-news-"}}, 3)
		c, other := ready(t, dialPipe(t, d)), ready(t, dialPipe(t, d))
		join(t, c, "public-news-eu")
		for range 300 {
			wantError(t, ask(t, c, "publish", "public-news-eu"), "FORBIDDEN_SCOPE", "publish", "public-news-eu")
			wantError(t, ask(t, c, "subscribe", "public-x"), "FORBIDDEN_SCOPE", "subscribe", "public-x")
		}
		join(t, c, "public-news-us")
		join(t, other, "public-news-eu")
	})
}

func TestUnsubscribeRoundTrip(t *testing.T) {
	ws, _ := newTestConn(t, "test-secret")
	sendJSON(t, ws, map[string]any{"type": "subscribe", "channel": "public-x"})
	if got := readJSON(t, ws); got["type"] != "subscribed" {
		t.Fatalf("expected subscribed, got %+v", got)
	}
	sendJSON(t, ws, map[string]any{"type": "unsubscribe", "channel": "public-x"})
	if got := readJSON(t, ws); got["type"] != "unsubscribed" || got["channel"] != "public-x" {
		t.Fatalf("expected unsubscribed/public-x, got %+v", got)
	}
	// Idempotent — unsubscribe again should still ack
	sendJSON(t, ws, map[string]any{"type": "unsubscribe", "channel": "public-x"})
	if got := readJSON(t, ws); got["type"] != "unsubscribed" {
		t.Fatalf("expected idempotent unsubscribed, got %+v", got)
	}
}

// wantError asserts an error frame with the given code, op and channel.
// An empty op or channel means the field must be absent.
func wantError(t *testing.T, got map[string]any, code, op, channel string) {
	t.Helper()
	if got["type"] != "error" || got["code"] != code {
		t.Fatalf("want error %s, got %+v", code, got)
	}
	if _, ok := got["message"].(string); !ok {
		t.Fatalf("error frame without message: %+v", got)
	}
	for _, f := range []struct{ key, want string }{{"op", op}, {"channel", channel}} {
		v, present := got[f.key]
		switch {
		case f.want == "" && present:
			t.Fatalf("%s: want no %q field, got %+v", code, f.key, got)
		case f.want != "" && v != f.want:
			t.Fatalf("%s: want %s %q, got %+v", code, f.key, f.want, got)
		}
	}
}

// TestBinaryFrameRejectedWithBADFrame is the PROTOCOL.md §2 conformance
// fix: a binary data frame, even one whose payload is a valid subscribe,
// must get BAD_FRAME with no op or channel, must not create a subscription,
// and must leave the connection open for later text frames.
func TestBinaryFrameRejectedWithBADFrame(t *testing.T) {
	c, _ := newTestConn(t, "test-signing-secret")
	frame := []byte(`{"type":"subscribe","channel":"public-bin"}`)
	if err := c.Write(context.Background(), websocket.MessageBinary, frame); err != nil {
		t.Fatal(err)
	}
	got := readJSON(t, c)
	wantError(t, got, "BAD_FRAME", "", "")
	if got["message"] != "binary frames are not supported" {
		t.Fatalf("BAD_FRAME message: got %+v", got)
	}

	// No subscription was created: a publish to that channel must fail.
	sendJSON(t, c, map[string]any{"type": "publish", "channel": "public-bin", "data": 1})
	wantError(t, readJSON(t, c), "NOT_SUBSCRIBED", "publish", "public-bin")

	// Text frames still work on the same connection.
	sendJSON(t, c, map[string]any{"type": "subscribe", "channel": "public-bin"})
	if got := readJSON(t, c); got["type"] != "subscribed" || got["channel"] != "public-bin" {
		t.Fatalf("text subscribe after BAD_FRAME: got %+v", got)
	}
}

// TestErrorFramesCarryOpAndChannel covers the error-frame contract: errors
// answering a subscribe, unsubscribe or publish frame echo "op" and the
// channel exactly as sent; BAD_JSON and BAD_TYPE carry neither.
func TestErrorFramesCarryOpAndChannel(t *testing.T) {
	c, _ := newTestConn(t, "test-signing-secret")

	sendJSON(t, c, map[string]any{"type": "subscribe", "channel": "_internal"})
	wantError(t, readJSON(t, c), "RESERVED_CHANNEL", "subscribe", "_internal")

	sendJSON(t, c, map[string]any{"type": "subscribe", "channel": "private-y", "token": "garbage"})
	wantError(t, readJSON(t, c), "AUTH_FAILED", "subscribe", "private-y")

	sendJSON(t, c, map[string]any{"type": "unsubscribe", "channel": "bad\x01name"})
	wantError(t, readJSON(t, c), "BAD_CHANNEL", "unsubscribe", "bad\x01name")

	sendJSON(t, c, map[string]any{"type": "unsubscribe"})
	wantError(t, readJSON(t, c), "BAD_CHANNEL", "unsubscribe", "")

	sendJSON(t, c, map[string]any{"type": "publish", "channel": "public-z", "data": 1})
	wantError(t, readJSON(t, c), "NOT_SUBSCRIBED", "publish", "public-z")

	if err := c.Write(context.Background(), websocket.MessageText, []byte(`{"type":`)); err != nil {
		t.Fatal(err)
	}
	wantError(t, readJSON(t, c), "BAD_JSON", "", "")

	sendJSON(t, c, map[string]any{"type": "nope", "channel": "public-x"})
	wantError(t, readJSON(t, c), "BAD_TYPE", "", "")
}

// TestOverlongChannelNotEchoed bounds what an error frame can cost. Echoing
// the channel of a frame rejected for a too-long name let one 64 KiB frame
// queue an error of up to 384 KiB (json.Marshal writes '<' as \u003c), with
// no rate limit, 64 deep per conn. Such a name can never be a real channel,
// so the error carries op and code but not the channel, and stays small. A
// name at the limit is still echoed exactly.
func TestOverlongChannelNotEchoed(t *testing.T) {
	c, _ := newTestConn(t, "test-signing-secret")
	c.SetReadLimit(1 << 20) // so an oversized error frame fails the size check below, not the read

	// Written by hand: json.Marshal would escape the '<'s past the read limit.
	frame := `{"type":"subscribe","channel":"` + strings.Repeat("<", 60_000) + `"}`
	if err := c.Write(context.Background(), websocket.MessageText, []byte(frame)); err != nil {
		t.Fatal(err)
	}
	_, raw, err := c.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > 1024 {
		t.Fatalf("error frame for an overlong channel is %d bytes, want under 1 KiB", len(raw))
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal %q: %v", raw, err)
	}
	wantError(t, got, "BAD_CHANNEL", "subscribe", "")

	atLimit := "private-" + strings.Repeat("<", maxChannelNameLen-len("private-"))
	sendJSON(t, c, map[string]any{"type": "subscribe", "channel": atLimit, "token": "garbage"})
	wantError(t, readJSON(t, c), "AUTH_FAILED", "subscribe", atLimit)
}

// TestPublishDoesNotInflatePayload pins the event envelope to the size of
// what was published. json.Marshal HTML-escapes '<', '>' and '&' inside a
// json.RawMessage (each becomes a six-byte \u00XX), so a 60 KB publish of
// '<' used to reach every subscriber as a ~360 KB event: a 6x amplifier on
// top of the fanout itself.
func TestPublishDoesNotInflatePayload(t *testing.T) {
	conns := newSharedEnvConns(t, PolicyDisconnect{}, 2)
	pub, sub := conns[0], conns[1]
	sub.SetReadLimit(1 << 20) // room to observe an inflated event
	for _, c := range []*websocket.Conn{sub, pub} {
		sendJSON(t, c, map[string]any{"type": "subscribe", "channel": "inflate"})
		if got := readJSON(t, c); got["type"] != "subscribed" {
			t.Fatalf("ack: %+v", got)
		}
	}

	payload := strings.Repeat("<&>", 20000) // 60,000 bytes of HTML-special chars
	wctx, wcancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer wcancel()
	frame := `{"type":"publish","channel":"inflate","data":"` + payload + `"}`
	if err := pub.Write(wctx, websocket.MessageText, []byte(frame)); err != nil {
		t.Fatalf("publish: %v", err)
	}

	rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, raw, err := sub.Read(rctx)
	if err != nil {
		t.Fatalf("sub read: %v", err)
	}
	if limit := len(payload) + 200; len(raw) > limit {
		t.Fatalf("event is %d bytes for a %d-byte payload (limit %d): payload was re-escaped", len(raw), len(payload), limit)
	}
	var ev struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &ev); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if ev.Data != payload {
		t.Fatalf("data changed in transit (%d bytes in, %d out)", len(payload), len(ev.Data))
	}
}

// TestPublishRejectsInvalidUTF8: json.Unmarshal accepts any byte above 0x1f
// inside a JSON string and json.RawMessage keeps the raw bytes, so a publish
// carrying invalid UTF-8 used to be relayed inside a text frame. RFC 6455
// requires a browser to fail the connection on invalid UTF-8 in a text
// message, so one such publish disconnected every browser on the channel.
// The server must refuse the frame and relay nothing.
func TestPublishRejectsInvalidUTF8(t *testing.T) {
	conns := newSharedEnvConns(t, PolicyDisconnect{}, 2)
	pub, sub := conns[0], conns[1]
	for _, c := range []*websocket.Conn{sub, pub} {
		sendJSON(t, c, map[string]any{"type": "subscribe", "channel": "utf8"})
		if got := readJSON(t, c); got["type"] != "subscribed" {
			t.Fatalf("ack: %+v", got)
		}
	}

	wctx, wcancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer wcancel()
	bad := []byte("{\"type\":\"publish\",\"channel\":\"utf8\",\"data\":\"\xff\xfe\"}")
	if err := pub.Write(wctx, websocket.MessageText, bad); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if got := readJSON(t, pub); got["type"] != "error" || got["code"] != "BAD_JSON" {
		t.Fatalf("publisher: want a BAD_JSON error, got %+v", got)
	}

	rctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, raw, err := sub.Read(rctx); err == nil {
		t.Fatalf("subscriber received a relayed frame: %q", raw)
	}
}

// TestSharedEnvConnOutlivesTenSeconds is the regression for the shared test
// server giving every Run a hard 10 s lifetime: a test that ran past it had
// its socket torn down under it and failed with a connection reset that said
// nothing about the code under test.
func TestSharedEnvConnOutlivesTenSeconds(t *testing.T) {
	t.Parallel()
	conns := newSharedEnvConns(t, PolicyDisconnect{}, 1)
	time.Sleep(10500 * time.Millisecond)
	sendJSON(t, conns[0], map[string]any{"type": "subscribe", "channel": "public-late"})
	if got := readJSON(t, conns[0]); got["type"] != "subscribed" {
		t.Fatalf("ack after 10.5 s: %+v", got)
	}
}
