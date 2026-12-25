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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EthanY33/wirefan/internal/fanout"
	"github.com/EthanY33/wirefan/internal/hub"
	"github.com/EthanY33/wirefan/internal/metrics"
	"github.com/EthanY33/wirefan/internal/registry"
	"github.com/coder/websocket"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"golang.org/x/time/rate"
)

// series reads every series of vec, named by its labels.
func series(t *testing.T, vec *prometheus.CounterVec) map[string]float64 {
	t.Helper()
	ch := make(chan prometheus.Metric)
	go func() {
		vec.Collect(ch)
		close(ch)
	}()
	got := map[string]float64{}
	for m := range ch {
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			t.Errorf("reading a counter: %v", err)
		}
		var labels []string
		for _, l := range d.GetLabel() {
			labels = append(labels, l.GetName()+"="+l.GetValue())
		}
		got[strings.Join(labels, ",")] = d.GetCounter().GetValue()
	}
	return got
}

// raised returns how much each series of vec went up while do ran, without
// those that did not. The counters are process-wide, so only the difference
// means anything.
func raised(t *testing.T, vec *prometheus.CounterVec, do func()) map[string]float64 {
	t.Helper()
	before := series(t, vec)
	do()
	diff := map[string]float64{}
	for name, v := range series(t, vec) {
		if d := v - before[name]; d != 0 {
			diff[name] = d
		}
	}
	return diff
}

// TestRateLimitedCounted checks every way a request can be refused by a rate
// limit: it is counted once, under the limit that refused it, and it uses up
// nothing of the limits that come after that one.
func TestRateLimitedCounted(t *testing.T) {
	// limited returns a conn on "public-x" whose three limits have room for
	// this many requests. It has no socket, because handle never touches it.
	limited := func(t *testing.T, conn, address, key int) *Conn {
		reg := registry.NewSyncMap()
		return &Conn{
			apiKeyID:    "test-key",
			send:        newSendQueue(),
			registry:    reg,
			fanout:      fanout.NewPerConn(),
			rateLimit:   budget(t, key),
			keyIPLimit:  budget(t, address),
			keyIPBucket: "test-key|203.0.113.5",
			connRate:    rate.NewLimiter(0, conn),
			controlRate: rate.NewLimiter(0, conn),
			policy:      PolicyDisconnect{},
			subs:        map[string]*registry.Channel{"public-x": reg.GetOrCreate("public-x")},
			limits:      Limits{}.WithDefaults(),
		}
	}
	request := func(c *Conn, typ string) {
		c.handle(context.Background(), []byte(`{"type":"`+typ+`","channel":"public-x"}`))
	}

	for _, tc := range []struct {
		scope              string
		conn, address, key int
		code               string
		publish, control   string // the message, by what was refused
	}{
		{"conn", 0, 1, 1, "RATE_LIMITED_CONN", "too many publishes on this connection", "too many control ops on this connection"},
		{"key_ip", 1, 0, 1, "RATE_LIMITED", addressRefusal, addressRefusal},
		{"key", 1, 1, 0, "RATE_LIMITED", "too many publishes for this API key", "too many control ops"},
	} {
		for _, typ := range []string{"publish", "subscribe", "unsubscribe"} {
			t.Run(tc.scope+"/"+typ, func(t *testing.T) {
				op, message := "control", tc.control
				if typ == "publish" {
					op, message = "publish", tc.publish
				}
				c := limited(t, tc.conn, tc.address, tc.key)

				got := raised(t, metrics.RateLimited, func() { request(c, typ) })
				if want := (map[string]float64{"op=" + op + ",scope=" + tc.scope: 1}); !maps.Equal(got, want) {
					t.Errorf("the refusal raised %v, want %v", got, want)
				}
				var reply errorFrame
				raw := nextFrame(c)
				if err := json.Unmarshal(raw, &reply); err != nil || reply != (errorFrame{"error", tc.code, message, typ, "public-x", ""}) {
					t.Errorf("got %s, want a %s error saying %q", raw, tc.code, message)
				}
				if tc.scope == "conn" && !c.keyIPLimit.Allow(c.keyIPBucket) {
					t.Error("the refusal also used up the address's budget")
				}
				if tc.scope != "key" && !c.rateLimit.Allow(c.apiKeyID) {
					t.Error("the refusal also used up the key's budget")
				}
			})
		}
	}

	t.Run("let through", func(t *testing.T) {
		c := limited(t, 3, 3, 3)
		got := raised(t, metrics.RateLimited, func() {
			request(c, "subscribe")
			request(c, "publish")
			request(c, "unsubscribe")
		})
		if len(got) != 0 {
			t.Errorf("requests that were let through raised %v", got)
		}
		for frame := nextFrame(c); frame != nil; frame = nextFrame(c) {
			if bytes.Contains(frame, []byte(`"type":"error"`)) {
				t.Errorf("a request inside every limit was refused: %s", frame)
			}
		}
	})
}

// stallingWriter is a ResponseWriter whose hijacked conn takes no more data from
// one of its writes on, as happens once the peer has stopped reading and every
// buffer on the way is full. The handshake response is already out by then, so
// write 1 is the hello.
type stallingWriter struct {
	http.ResponseWriter
	at int // the first write that stalls; 0 for none
}

func (w stallingWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	nc, rw, err := w.ResponseWriter.(http.Hijacker).Hijack()
	if err != nil {
		return nil, nil, err
	}
	c := &stallingConn{Conn: nc, at: w.at, closed: make(chan struct{})}
	rw.Writer.Reset(c)
	return c, rw, nil
}

type stallingConn struct {
	net.Conn
	at, writes int // coder/websocket writes one frame at a time
	closeOnce  sync.Once
	closed     chan struct{}
}

func (c *stallingConn) Write(p []byte) (int, error) {
	if c.writes++; c.at != 0 && c.writes >= c.at {
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

func (c *stallingConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// fullQueue is a Policy that finds the send queue full every time.
type fullQueue struct{}

func (fullQueue) Apply(*sendQueue, []byte, func()) error { return ErrSlowConsumer }

// waitNoConns waits until the conns of earlier tests have been counted as
// closed. A test can finish before Run has returned for the conns it dialed.
func waitNoConns(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); metrics.SnapshotBasic()["connections"] != 0; {
		if time.Now().After(deadline) {
			t.Fatal("conns of earlier tests are still open")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestConnClosedReason ends a conn in every way one can end. It must be
// counted once, under the reason that ended it and under no other.
func TestConnClosedReason(t *testing.T) {
	const key = "test-key"
	revoke := func(h *hub.Hub) { h.CloseKey(key, websocket.StatusPolicyViolation, "key revoked") }

	// dial and dialRaw return once the hello is in, so the hub tracks the conn
	// and its pumps have read the timers. A raw client answers nothing.
	dial := func(t *testing.T, wsURL string) *websocket.Conn {
		t.Helper()
		c := dialWS(t, wsURL)
		if got := readJSON(t, c); got["type"] != "connected" {
			t.Fatalf("hello: %+v", got)
		}
		return c
	}
	dialRaw := func(t *testing.T, wsURL string) (net.Conn, *bufio.Reader) {
		t.Helper()
		nc, br := rawDial(t, wsURL)
		if _, _, err := readRawFrame(br); err != nil {
			t.Fatalf("hello: %v", err)
		}
		return nc, br
	}
	// untilClosed reads c until it ends, which also answers the close frame.
	untilClosed := func(c *websocket.Conn) {
		for {
			if _, _, err := c.Read(context.Background()); err != nil {
				return
			}
		}
	}

	for _, tc := range []struct {
		name    string
		want    []string // the reasons to be counted, one for each conn that end opens
		policy  Policy
		stallAt int // see stallingWriter.at
		end     func(t *testing.T, wsURL string, h *hub.Hub)
	}{
		{
			name: "the client closes it", want: []string{"client"}, policy: PolicyDisconnect{},
			end: func(t *testing.T, wsURL string, _ *hub.Hub) {
				_ = dial(t, wsURL).Close(websocket.StatusNormalClosure, "")
			},
		},
		{
			name: "the client's connection breaks", want: []string{"client"}, policy: PolicyDisconnect{},
			end: func(t *testing.T, wsURL string, _ *hub.Hub) {
				nc, _ := dialRaw(t, wsURL)
				_ = nc.Close()
			},
		},
		{
			name: "the client breaks the protocol", want: []string{"client"}, policy: PolicyDisconnect{},
			end: func(t *testing.T, wsURL string, _ *hub.Hub) {
				nc, _ := dialRaw(t, wsURL)
				_ = writeRawFrame(nc, 0x3, nil) // no such opcode
			},
		},
		{
			name: "a message over the size limit", want: []string{"message_too_big"}, policy: PolicyDisconnect{},
			end: func(t *testing.T, wsURL string, _ *hub.Hub) {
				nc, _ := dialRaw(t, wsURL)
				_ = writeRawFrame(nc, 0x1, bytes.Repeat([]byte("x"), 70_000))
			},
		},
		{
			name: "a full send queue", want: []string{"slow_consumer"}, policy: fullQueue{},
			end: func(t *testing.T, wsURL string, _ *hub.Hub) {
				c := dial(t, wsURL)
				sendJSON(t, c, map[string]any{"type": "subscribe", "channel": "public-x"})
				if got := readJSON(t, c); got["type"] != "subscribed" {
					t.Fatalf("subscribe: %+v", got)
				}
				sendJSON(t, c, map[string]any{"type": "publish", "channel": "public-x", "data": 1})
				untilClosed(c)
			},
		},
		{
			name: "its key is revoked", want: []string{"key_revoked"}, policy: PolicyDisconnect{},
			end: func(t *testing.T, wsURL string, h *hub.Hub) {
				c := dial(t, wsURL)
				revoke(h)
				untilClosed(c)
			},
		},
		{
			name: "its key was revoked during the upgrade", want: []string{"key_revoked"}, policy: PolicyDisconnect{},
			end: func(t *testing.T, wsURL string, h *hub.Hub) {
				revoke(h)
				untilClosed(dialWS(t, wsURL))
			},
		},
		{
			name: "the server shuts down", want: []string{"shutdown"}, policy: PolicyDisconnect{},
			end: func(t *testing.T, wsURL string, h *hub.Hub) {
				go untilClosed(dial(t, wsURL))
				h.Drain(context.Background(), 30*time.Second)
			},
		},
		{
			name: "the server started to shut down during the upgrade", want: []string{"shutdown"}, policy: PolicyDisconnect{},
			end: func(t *testing.T, wsURL string, h *hub.Hub) {
				h.Drain(context.Background(), 30*time.Second)
				untilClosed(dialWS(t, wsURL))
			},
		},
		{
			// The client ignores the close, so the shutdown finds the conn still
			// open and cuts it off. What ended it is still the revoked key.
			name: "its key is revoked just before a shutdown", want: []string{"key_revoked"}, policy: PolicyDisconnect{},
			end: func(t *testing.T, wsURL string, h *hub.Hub) {
				_, br := dialRaw(t, wsURL)
				revoke(h)
				if op, _, err := readRawFrame(br); err != nil || op != 0x8 {
					t.Fatalf("want a close frame, got opcode %#x, err %v", op, err)
				}
				h.Drain(context.Background(), 10*time.Millisecond)
			},
		},
		{
			name: "a ping without an answer", want: []string{"liveness"}, policy: PolicyDisconnect{},
			end: func(t *testing.T, wsURL string, _ *hub.Hub) {
				setKeepalive(t, 20*time.Millisecond, 50*time.Millisecond)
				dialRaw(t, wsURL)
			},
		},
		{
			name: "a message the client does not take", want: []string{"write_timeout"}, policy: PolicyDisconnect{},
			stallAt: 1,
			end: func(t *testing.T, wsURL string, _ *hub.Hub) {
				setWriteDeadline(t, 20*time.Millisecond)
				rawDial(t, wsURL)
			},
		},
		{
			// The library gives writing a ping, or the answer to one, 5 s of its
			// own. Our timers are an hour here, so that is what ends both conns.
			name: "a ping, or the answer to one, that the client does not take", want: []string{"liveness", "write_timeout"}, policy: PolicyDisconnect{},
			stallAt: 2,
			end: func(t *testing.T, wsURL string, _ *hub.Hub) {
				setKeepalive(t, time.Hour, time.Hour)
				nc, _ := dialRaw(t, wsURL)
				if err := writeRawFrame(nc, 0x9, nil); err != nil {
					t.Fatal(err)
				}
				setKeepalive(t, 20*time.Millisecond, time.Hour)
				dialRaw(t, wsURL)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := hub.New()
			rl := budget(t, 100)
			ended := make(chan struct{}, len(tc.want))
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := websocket.Accept(stallingWriter{w, tc.stallAt}, r, nil)
				if err != nil {
					return
				}
				_ = Run(r.Context(), c, "01HTEST", key, Deps{
					Registry:      registry.NewSyncMap(),
					SigningSecret: "test-signing-secret",
					Fanout:        fanout.NewPerConn(),
					RateLimit:     rl,
					Policy:        tc.policy,
					Hub:           h,
				})
				ended <- struct{}{}
			}))
			t.Cleanup(srv.Close)
			want := map[string]float64{}
			for _, reason := range tc.want {
				want["reason="+reason] = 1
			}

			waitNoConns(t)
			got := raised(t, metrics.ConnClosed, func() {
				tc.end(t, strings.Replace(srv.URL, "http", "ws", 1), h)
				for range tc.want {
					select {
					case <-ended:
					case <-time.After(30 * time.Second):
						t.Fatal("Run has not returned")
					}
				}
			})
			if !maps.Equal(got, want) {
				t.Errorf("counted %v, want %v", got, want)
			}
		})
	}
}
