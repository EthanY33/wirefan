package conn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EthanY33/wirefan/internal/fanout"
	"github.com/EthanY33/wirefan/internal/hub"
	"github.com/EthanY33/wirefan/internal/metrics"
	"github.com/EthanY33/wirefan/internal/ratelimit"
	"github.com/EthanY33/wirefan/internal/registry"
	"github.com/coder/websocket"
	"golang.org/x/time/rate"
)

// serveLimits serves conns that share one registry, hub and API key, as those of
// one server do, with the limits l. Like run in cmd/wirefan it makes the bucket
// for the key from l as well. The server cannot write the Nth frame, nor any
// after it, to a client that dials with ?stall=N (see stallingWriter).
func serveLimits(t *testing.T, l Limits) (string, registry.Registry) {
	t.Helper()
	reg := registry.NewSyncMap()
	h := hub.New()
	fan := fanout.NewPerConn()
	key := l.WithDefaults()
	rl := ratelimit.New(key.KeyRate, key.KeyBurst, time.Hour)
	t.Cleanup(rl.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stallAt, _ := strconv.Atoi(r.URL.Query().Get("stall"))
		c, err := websocket.Accept(stallingWriter{w, stallAt}, r, nil)
		if err != nil {
			return
		}
		_ = Run(r.Context(), c, "01HTEST", "test-key", Deps{
			Registry:      reg,
			SigningSecret: "test-signing-secret",
			Fanout:        fan,
			RateLimit:     rl,
			Policy:        PolicyDisconnect{},
			Hub:           h,
			Limits:        l,
		})
	}))
	t.Cleanup(srv.Close)
	return strings.Replace(srv.URL, "http", "ws", 1), reg
}

// dialReady is dialWS for a client that has read its hello and takes messages of
// any size a test sends.
func dialReady(t *testing.T, wsURL string) *websocket.Conn {
	t.Helper()
	return ready(t, dialWS(t, wsURL))
}

func ready(t *testing.T, c *websocket.Conn) *websocket.Conn {
	t.Helper()
	c.SetReadLimit(4 << 20)
	if got := readJSON(t, c); got["type"] != "connected" {
		t.Fatalf("hello: %+v", got)
	}
	return c
}

// rawPipe is rawDial for a client on a pipe in memory, with a server of its own
// that has the limits l. A pipe has no buffer, so the server can write no more
// than the client reads, and on every machine it stops at the same byte.
func rawPipe(t *testing.T, l Limits) (net.Conn, *bufio.Reader) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	for name, value := range map[string]string{
		"Connection": "Upgrade", "Upgrade": "websocket", "Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "AAAAAAAAAAAAAAAAAAAAAA==",
	} {
		req.Header.Set(name, value)
	}
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	c, err := websocket.Accept(pipeResponse{httptest.NewRecorder(), server}, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	key := l.WithDefaults()
	rl := ratelimit.New(key.KeyRate, key.KeyBurst, time.Hour)
	t.Cleanup(rl.Close)
	go func() {
		_ = Run(context.Background(), c, "01HTEST", "test-key", Deps{
			Registry:      registry.NewSyncMap(),
			SigningSecret: "test-signing-secret",
			Fanout:        fanout.NewPerConn(),
			RateLimit:     rl,
			Policy:        PolicyDisconnect{},
			Hub:           hub.New(),
			Limits:        l,
		})
	}()
	return client, bufio.NewReader(client)
}

// pipeResponse is a ResponseWriter whose hijacked conn is the server's end of a
// pipe.
type pipeResponse struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (w pipeResponse) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}

// ask sends one request and returns the answer to it.
func ask(t *testing.T, c *websocket.Conn, typ, channel string) map[string]any {
	t.Helper()
	sendJSON(t, c, map[string]any{"type": typ, "channel": channel})
	return readJSON(t, c)
}

// join subscribes c to channel.
func join(t *testing.T, c *websocket.Conn, channel string) {
	t.Helper()
	if got := ask(t, c, "subscribe", channel); got["type"] != "subscribed" {
		t.Fatalf("subscribe to %s: %+v", channel, got)
	}
}

// flood sends n requests for channel at once and counts the answers: by code for
// those that were refused, by type for the others.
func flood(t *testing.T, c *websocket.Conn, typ, channel string, n int) map[string]int {
	t.Helper()
	for i := 0; i < n; i++ {
		sendJSON(t, c, map[string]any{"type": typ, "channel": channel})
	}
	got := map[string]int{}
	for i := 0; i < n; i++ {
		reply := readJSON(t, c)
		if code, refused := reply["code"].(string); refused {
			got[code]++
		} else {
			got[reply["type"].(string)]++
		}
	}
	return got
}

// TestConfiguredLimits changes one limit at a time and checks that a client
// meets it where it was put.
func TestConfiguredLimits(t *testing.T) {
	t.Run("channels per conn", func(t *testing.T) {
		wsURL, _ := serveLimits(t, Limits{MaxChannelsPerConn: 2})
		c := dialReady(t, wsURL)
		join(t, c, "public-1")
		join(t, c, "public-2")
		wantError(t, ask(t, c, "subscribe", "public-3"), "LIMIT_CHANNELS", "subscribe", "public-3")
	})

	t.Run("subscribers per channel", func(t *testing.T) {
		wsURL, _ := serveLimits(t, Limits{MaxSubscribersPerChannel: 2})
		join(t, dialReady(t, wsURL), "public-x")
		join(t, dialReady(t, wsURL), "public-x")
		wantError(t, ask(t, dialReady(t, wsURL), "subscribe", "public-x"), "LIMIT_SUBSCRIBERS", "subscribe", "public-x")
	})

	// 60 requests are within every default limit. Here one more is let through
	// each second, so a server would have to spend most of a minute on them
	// before it refused none.
	const sent, burst = 60, 5
	t.Run("publishes per conn", func(t *testing.T) {
		wsURL, _ := serveLimits(t, Limits{ConnPublishRate: 1, ConnPublishBurst: burst})
		c := dialReady(t, wsURL)
		join(t, c, "public-x")
		got := flood(t, c, "publish", "public-x", sent)
		if got["event"] < burst || got["RATE_LIMITED_CONN"] == 0 || got["event"]+got["RATE_LIMITED_CONN"] != sent {
			t.Fatalf("%d publishes got %v, want at least %d events and RATE_LIMITED_CONN for the rest", sent, got, burst)
		}
	})
	t.Run("requests per key", func(t *testing.T) {
		wsURL, _ := serveLimits(t, Limits{KeyRate: 1, KeyBurst: burst})
		got := flood(t, dialReady(t, wsURL), "unsubscribe", "public-x", sent)
		if got["unsubscribed"] < burst || got["RATE_LIMITED"] == 0 || got["unsubscribed"]+got["RATE_LIMITED"] != sent {
			t.Fatalf("%d unsubscribes got %v, want at least %d acks and RATE_LIMITED for the rest", sent, got, burst)
		}
	})

	t.Run("smaller messages", func(t *testing.T) {
		const limit = 2000
		wsURL, _ := serveLimits(t, Limits{MaxFrameBytes: limit})
		c := dialReady(t, wsURL)
		// Neither is JSON, so the server answers the one it reads with BAD_JSON.
		if err := c.Write(context.Background(), websocket.MessageText, bytes.Repeat([]byte("x"), limit)); err != nil {
			t.Fatal(err)
		}
		wantError(t, readJSON(t, c), "BAD_JSON", "", "")
		// One byte over, so that the server reads all of it before it closes. Data
		// it left unread could reset the connection and lose the close frame.
		if err := c.Write(context.Background(), websocket.MessageText, bytes.Repeat([]byte("x"), limit+1)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.Read(context.Background()); websocket.CloseStatus(err) != websocket.StatusMessageTooBig {
			t.Fatalf("a message of %d bytes: got %v, want close code 1009", limit+1, err)
		}
	})

	t.Run("larger messages", func(t *testing.T) {
		wsURL, _ := serveLimits(t, Limits{MaxFrameBytes: 128 << 10})
		pub, sub := dialReady(t, wsURL), dialReady(t, wsURL)
		join(t, sub, "public-x")
		join(t, pub, "public-x")
		data := strings.Repeat("x", 100<<10)
		sendJSON(t, pub, map[string]any{"type": "publish", "channel": "public-x", "data": data})
		// The publisher first: if the message was refused, it is the one to hear so.
		for _, c := range []*websocket.Conn{pub, sub} {
			if got := readJSON(t, c); got["type"] != "event" || got["data"] != data {
				t.Fatalf("got a %v frame, want an event with the %d bytes that were published", got["type"], len(data))
			}
		}
	})
}

// TestRunAppliesLimits looks inside a running conn for what a client cannot see
// from outside without a stopwatch: the rates, and the two sizes that follow
// from a limit instead of being one. A server that sets no limit has to have
// exactly the rates 1.0 had, which are written out here.
func TestRunAppliesLimits(t *testing.T) {
	type buckets struct {
		publishRate  rate.Limit
		publishBurst int
		controlRate  rate.Limit
		controlBurst int
		queueSlots   int
	}
	for _, tc := range []struct {
		name   string
		limits Limits
		want   buckets
	}{
		{"none set", Limits{}, buckets{50, 100, 20, 64, 320}},
		{
			"raised",
			Limits{KeyBurst: 1000, ConnPublishRate: 500, ConnPublishBurst: 600, MaxChannelsPerConn: 300},
			buckets{500, 600, 20, 300, 1620},
		},
		// The two that follow never drop below what they are by default.
		{
			"lowered",
			Limits{KeyBurst: 10, ConnPublishRate: 5, ConnPublishBurst: 6, MaxChannelsPerConn: 3},
			buckets{5, 6, 20, 64, 320},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wsURL, reg := serveLimits(t, tc.limits)
			join(t, dialReady(t, wsURL), "public-x")
			ch, ok := reg.Lookup("public-x")
			if !ok {
				t.Fatal("no channel after a subscribe")
			}
			ch.SubsMu.RLock()
			defer ch.SubsMu.RUnlock()
			if n := len(ch.Subscribers); n != 1 {
				t.Fatalf("the channel has %d subscribers, want 1", n)
			}
			for sub := range ch.Subscribers {
				c := sub.(*Conn)
				got := buckets{c.connRate.Limit(), c.connRate.Burst(), c.controlRate.Limit(), c.controlRate.Burst(), cap(c.send.ch)}
				if got != tc.want {
					t.Errorf("got %+v, want %+v", got, tc.want)
				}
			}
		})
	}
}

// TestSendQueueFollowsLimits: whatever limits an operator sets, the send queue
// holds the largest burst they allow, and it never holds more than about 4 MiB.
func TestSendQueueFollowsLimits(t *testing.T) {
	t.Run("holds the largest burst of a raised key burst", func(t *testing.T) {
		const burst = 1000
		q := newSendQueueSize(Limits{KeyBurst: burst}.WithDefaults().sendQueueSlots())
		for i := 0; i < burst; i++ {
			if !q.offer([]byte("x")) {
				t.Fatalf("small frame %d of a burst of %d was refused", i+1, burst)
			}
		}
	})

	// The same through Run, for the reader the queue is there for: one that takes
	// nothing while the burst arrives.
	t.Run("a stalled subscriber survives that burst", func(t *testing.T) {
		waitNoConns(t)
		setWriteDeadline(t, time.Hour) // only a full queue may end the conn here
		const burst = 1000
		wsURL, _ := serveLimits(t, Limits{KeyBurst: burst, ConnPublishBurst: burst})
		join(t, dialReady(t, wsURL+"?stall=3"), "public-x") // gets its hello and this ack, then nothing
		pub := dialReady(t, wsURL)
		join(t, pub, "public-x")

		dropped := raised(t, metrics.Dropped, func() {
			got := flood(t, pub, "publish", "public-x", burst)
			// The two subscribes came out of the same budget.
			if got["event"] < burst-2 {
				t.Errorf("%d publishes got %v, want at least %d events", burst, got, burst-2)
			}
			// readPump takes one message at a time, so by the time this is answered
			// every event has been offered to the stalled subscriber.
			ask(t, pub, "unsubscribe", "public-none")
		})
		if len(dropped) != 0 {
			t.Errorf("a subscriber was dropped during a burst its limits allow: %v", dropped)
		}
	})

	// A conn that publishes with a ref gets an ack next to each of its own events,
	// and the events of everybody else on its key as well. This one reads nothing
	// until all of them have been sent to it.
	for name, limits := range map[string]Limits{
		"default limits": {},
		"raised limits":  {KeyBurst: 1000, ConnPublishBurst: 600},
	} {
		t.Run("a stalled publisher survives the largest burst with its acks/"+name, func(t *testing.T) {
			setWriteDeadline(t, time.Hour) // only a full queue may end the conn here
			setKeepalive(t, time.Hour, time.Hour)
			l := limits.WithDefaults()
			d := Deps{
				Registry:      registry.NewSyncMap(),
				SigningSecret: "test-signing-secret",
				Fanout:        fanout.NewPerConn(),
				RateLimit:     budget(t, l.KeyBurst+3), // the burst, two subscribes and an unsubscribe
				Policy:        PolicyDisconnect{},
				Hub:           hub.New(),
				Limits:        limits,
			}
			pub, other := ready(t, dialPipe(t, d)), ready(t, dialPipe(t, d))
			join(t, pub, "public-x")
			join(t, other, "public-x")

			others := l.KeyBurst - l.ConnPublishBurst
			if got := flood(t, other, "publish", "public-x", others); got["event"] != others {
				t.Fatalf("%d publishes of another conn got %v, want an event for each", others, got)
			}
			for i := 0; i < l.ConnPublishBurst; i++ {
				sendJSON(t, pub, map[string]any{"type": "publish", "channel": "public-x", "ref": "p-17"})
			}
			// The answer to this one is the last frame.
			sendJSON(t, pub, map[string]any{"type": "unsubscribe", "channel": "public-none"})

			got := countTypes(t, pub, func(got map[string]int) bool { return got["unsubscribed"] != 0 })
			if want := (map[string]int{"event": l.KeyBurst, "published": l.ConnPublishBurst, "unsubscribed": 1}); !maps.Equal(got, want) {
				t.Errorf("the publisher got %v, want %v", got, want)
			}
		})
	}

	// The key admits about 200 of these requests, but each one gets an answer, and
	// each publish that it admits brings its event as well. The client reads the
	// first after it has sent the last, so the queue has to hold them all.
	t.Run("answers all that one conn may send at once", func(t *testing.T) {
		setWriteDeadline(t, time.Hour) // only a full queue may lose an answer here
		const channels, publishes = 1000, 600
		nc, br := rawPipe(t, Limits{MaxChannelsPerConn: channels, ConnPublishBurst: publishes})
		rawSubscribe(t, nc, br, "public-x")
		for i := 0; i < channels+publishes; i++ {
			request := `{"type":"publish","channel":"public-x","ref":"p-17"}`
			if i >= publishes {
				request = `{"type":"subscribe","channel":"public-x"}`
			}
			if err := writeRawFrame(nc, 0x1, []byte(request)); err != nil {
				t.Fatalf("request %d: %v", i+1, err)
			}
		}
		_ = nc.SetReadDeadline(time.Now().Add(20 * time.Second)) // before the first ping
		got := map[string]int{}
		for answers := 0; answers < channels+publishes; {
			_, raw, err := readRawFrame(br)
			var frame struct{ Type string }
			if err == nil {
				err = json.Unmarshal(raw, &frame)
			}
			if err != nil {
				t.Fatalf("%d requests got %d answers, all frames: %v: %v", channels+publishes, answers, got, err)
			}
			if got[frame.Type]++; frame.Type != "event" {
				answers++
			}
		}
		if got["event"] == 0 || got["event"] != got["published"] {
			t.Errorf("got %v, want an ack for every event and some of both", got)
		}
	})

	t.Run("bounds large frames", func(t *testing.T) {
		q := newSendQueue()
		frame := make([]byte, 1<<20)
		n := 0
		for q.offer(frame) {
			if n++; n > sendUnmeteredFrames {
				t.Fatal("the queue never refused a frame of 1 MiB")
			}
		}
		if got := q.bytes.Load(); n != 4 || got > sendQueueMaxBytes {
			t.Errorf("an unread queue took %d frames of 1 MiB, %d bytes, want 4 frames and at most %d bytes", n, got, sendQueueMaxBytes)
		}
	})

	// The bound for large frames must not come into play at the default limits. The
	// largest event they allow is one on a channel whose name is all line separators,
	// which take 3 bytes when sent and 6 when relayed. It comes in over
	// POST /v1/publish, whose body has more room for data than a publish frame of
	// the same size. writePump takes a frame from the channel first and off the byte
	// count after that, so for a moment the count includes a 65th frame.
	t.Run("takes 64 of the largest default events", func(t *testing.T) {
		name := strings.Repeat("\u2028", maxChannelNameLen/3)
		room := defaultMaxFrameBytes - len(`{"channel":"`+name+`","data":""}`)
		c := &Conn{send: newSendQueue(), policy: PolicyDisconnect{}}
		ch := registry.NewSyncMap().GetOrCreate(name)
		if err := hub.Subscribe(ch, c, 1); err != nil {
			t.Fatal(err)
		}
		Publish(context.Background(), fanout.NewPerConn(), ch, name, []byte(`"`+strings.Repeat("x", room)+`"`))
		event := nextFrame(c)
		if want := defaultMaxFrameBytes + 175; len(event) != want {
			t.Fatalf("a body of %d bytes made an event of %d bytes, want %d", defaultMaxFrameBytes, len(event), want)
		}

		q := newSendQueue()
		for i := 0; i < sendUnmeteredFrames; i++ {
			if !q.offer(event) {
				t.Fatalf("event %d of %d bytes refused", i+1, len(event))
			}
		}
		<-q.ch // as writePump does, before it calls release
		if !q.offer(event) {
			t.Errorf("an event of %d bytes was refused although the queue holds only %d", len(event), sendUnmeteredFrames-1)
		}
	})
}
