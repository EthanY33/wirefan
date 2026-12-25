package conn

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/EthanY33/wirefan/internal/fanout"
	"github.com/EthanY33/wirefan/internal/metrics"
	"github.com/EthanY33/wirefan/internal/registry"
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
			maxChannels: defaultMaxChannelsPerConn,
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
				if err := json.Unmarshal(raw, &reply); err != nil || reply != (errorFrame{"error", tc.code, message, typ, "public-x"}) {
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
