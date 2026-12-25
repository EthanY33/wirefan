package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EthanY33/wirefan/internal/auth"
	"github.com/EthanY33/wirefan/internal/conn"
	"github.com/EthanY33/wirefan/internal/fanout"
	"github.com/EthanY33/wirefan/internal/hub"
	"github.com/EthanY33/wirefan/internal/metrics"
	"github.com/EthanY33/wirefan/internal/ratelimit"
	"github.com/EthanY33/wirefan/internal/registry"
	"github.com/EthanY33/wirefan/internal/store"
	"github.com/coder/websocket"
	"github.com/oklog/ulid/v2"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// publishRig is a server made by New, so that these tests cover its wiring too,
// with two API keys. The tests publish with the credentials of one and open
// their sockets on the other, so what a socket does costs the first one nothing.
type publishRig struct {
	deps  Deps
	s     *Server
	web   *httptest.Server
	creds string // id and secret of the key that publishes
	keyID string // the key of the sockets
}

func newPublishRig(t *testing.T, change func(*Deps)) *publishRig {
	t.Helper()
	st := store.NewMemory()
	secret, err := auth.GenerateSecret()
	if err != nil {
		t.Fatal(err)
	}
	app, _ := st.CreateKey(context.Background(), "app", auth.HashSecret(secret))
	browsers, _ := st.CreateKey(context.Background(), "browsers", "")
	deps := Deps{
		Store:         st,
		AdminToken:    "admin-tok",
		Registry:      registry.NewSyncMap(),
		SigningSecret: "test-secret",
		Fanout:        fanout.NewPerConn(),
		RateLimit:     budget(t, 200), // the default burst
		Policy:        conn.PolicyDisconnect{},
		Hub:           hub.New(),
	}
	if change != nil {
		change(&deps)
	}
	s := New(Config{AllowedOrigins: []string{"*"}}, deps)
	web := httptest.NewServer(s.mux)
	t.Cleanup(web.Close)
	return &publishRig{deps, s, web, app.ID + ":" + secret, browsers.ID}
}

// budget returns a limiter that lets each key have n requests and never another,
// however long the test takes.
func budget(t *testing.T, n int) *ratelimit.Limiter {
	t.Helper()
	rl := ratelimit.New(0, n, time.Hour)
	t.Cleanup(rl.Close)
	return rl
}

// eachBackend runs test with the fanout and the registry a server has by
// default, and with the other one of each.
func eachBackend(t *testing.T, test func(t *testing.T, use func(*Deps))) {
	t.Run("per-conn", func(t *testing.T) { test(t, func(*Deps) {}) })
	t.Run("sharded", func(t *testing.T) {
		f := fanout.NewShardedPool(4)
		t.Cleanup(func() { _ = f.Close() })
		test(t, func(d *Deps) { d.Fanout, d.Registry = f, registry.NewSharded() })
	})
}

// post sends a publish and returns the answer.
func (r *publishRig) post(creds, body string) (status int, header http.Header, text string, err error) {
	req, err := http.NewRequest("POST", r.web.URL+"/v1/publish", strings.NewReader(body))
	if err != nil {
		return 0, nil, "", err
	}
	req.Header.Set("Authorization", "Bearer "+creds)
	res, err := r.web.Client().Do(req)
	if err != nil {
		return 0, nil, "", err
	}
	defer func() { _ = res.Body.Close() }()
	reply, err := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, strings.TrimSpace(string(reply)), err
}

// try sends a publish that has to be accepted and returns the id of the event.
func (r *publishRig) try(body string) (id string, err error) {
	status, header, text, err := r.post(r.creds, body)
	if err != nil {
		return "", err
	}
	var reply struct {
		ID string `json:"id"`
	}
	err = json.Unmarshal([]byte(text), &reply)
	if err == nil {
		_, err = ulid.ParseStrict(reply.ID)
	}
	if err != nil || status != http.StatusAccepted || header.Get("Content-Type") != "application/json" {
		return "", fmt.Errorf("publish answered %d %q (%v), want 202 with the id of the event in JSON", status, text, err)
	}
	return reply.ID, nil
}

func (r *publishRig) publish(t *testing.T, body string) string {
	t.Helper()
	id, err := r.try(body)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// refuse sends a publish that has to be refused with status and returns the rest
// of the answer.
func (r *publishRig) refuse(t *testing.T, creds, body string, status int) (header http.Header, text string) {
	t.Helper()
	got, header, text, err := r.post(creds, body)
	if err != nil || got != status {
		t.Fatalf("publish answered %d %q (%v), want %d", got, text, err, status)
	}
	return header, text
}

// frame is what the server sent on a socket.
type frame struct {
	raw            string
	Type, Code, ID string
	SocketID       string `json:"socket_id"`
	Data           json.RawMessage
}

// readFrame returns the next frame on c. The deadline only ends a test that has
// already failed.
func readFrame(c *websocket.Conn) (frame, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, raw, err := c.Read(ctx)
	if err != nil {
		return frame{}, err
	}
	f := frame{raw: string(raw)}
	return f, json.Unmarshal(raw, &f)
}

func nextFrame(t *testing.T, c *websocket.Conn) frame {
	t.Helper()
	f, err := readFrame(c)
	if err != nil {
		t.Fatalf("reading a frame: %v", err)
	}
	return f
}

// request sends msg on c.
func request(c *websocket.Conn, msg string) error {
	return c.Write(context.Background(), websocket.MessageText, []byte(msg))
}

// connect opens a socket.
func (r *publishRig) connect(t *testing.T) (c *websocket.Conn, socketID string) {
	t.Helper()
	url := strings.Replace(r.web.URL, "http", "ws", 1) + "/v1/connect?key=" + r.keyID
	c, _, err := websocket.Dial(context.Background(), url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	c.SetReadLimit(4 << 20)
	return c, nextFrame(t, c).SocketID
}

// subscribe opens a socket and subscribes it to channels.
func (r *publishRig) subscribe(t *testing.T, channels ...string) *websocket.Conn {
	t.Helper()
	c, socketID := r.connect(t)
	for _, channel := range channels {
		var token string
		if conn.ChannelRequiresAuth(channel) {
			var err error
			token, err = auth.SignToken(r.deps.SigningSecret, socketID, channel, time.Now().Add(time.Minute))
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := request(c, `{"type":"subscribe","channel":"`+channel+`","token":"`+token+`"}`); err != nil {
			t.Fatal(err)
		}
		if got := nextFrame(t, c); got.Type != "subscribed" {
			t.Fatalf("subscribe to %s: got %s", channel, got.raw)
		}
	}
	return c
}

// publishCounts is what the metrics say about publishes. They belong to the
// whole process, so a test looks at how much they went up.
type publishCounts struct {
	published  float64 // wirefan_messages_published_total
	broadcasts uint64  // samples in wirefan_broadcast_latency_seconds
	refused    float64 // wirefan_rate_limited_total{scope="key",op="publish"}
	refusedAll float64 // the same for every scope and op
}

func countPublishes(t *testing.T) publishCounts {
	t.Helper()
	read := func(m prometheus.Metric) *dto.Metric {
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			t.Fatal(err)
		}
		return &d
	}
	n := publishCounts{
		published:  read(metrics.Published).GetCounter().GetValue(),
		broadcasts: read(metrics.Latency).GetHistogram().GetSampleCount(),
		refused:    read(metrics.RateLimited.WithLabelValues("key", "publish")).GetCounter().GetValue(),
	}
	for _, scope := range []string{"conn", "key_ip", "key"} {
		for _, op := range []string{"publish", "control"} {
			n.refusedAll += read(metrics.RateLimited.WithLabelValues(scope, op)).GetCounter().GetValue()
		}
	}
	return n
}

func (n publishCounts) since(before publishCounts) publishCounts {
	return publishCounts{
		n.published - before.published,
		n.broadcasts - before.broadcasts,
		n.refused - before.refused,
		n.refusedAll - before.refusedAll,
	}
}

// TestRESTPublish: a subscriber cannot tell an event that came in over
// POST /v1/publish from one published on a socket. Apart from the id the two
// frames are the same byte for byte.
func TestRESTPublish(t *testing.T) {
	eachBackend(t, func(t *testing.T, use func(*Deps)) {
		r := newPublishRig(t, use)
		for _, channel := range []string{"public-room", "private-room"} {
			sub := r.subscribe(t, channel)
			for _, tc := range []struct{ name, data, relayed string }{
				{
					"spaces go and nothing else changes",
					`, "data" : { "html" : "<b>&amp;</b>",
						"escapes": "\u00e9\u2028", "n": [ 1.50, -0 ] }`,
					`{"html":"<b>&amp;</b>","escapes":"\u00e9\u2028","n":[1.50,-0]}`,
				},
				{"no data is null", ``, `null`},
			} {
				t.Run(channel+"/"+tc.name, func(t *testing.T) {
					want := func(id string) string {
						return `{"channel":"` + channel + `","data":` + tc.relayed + `,"id":"` + id + `","type":"event"}`
					}
					fields := `"channel": "` + channel + `"` + tc.data + `}`
					if err := request(sub, `{"type":"publish", `+fields); err != nil {
						t.Fatal(err)
					}
					if got := nextFrame(t, sub); got.raw != want(got.ID) {
						t.Errorf("published on a socket:\ngot  %s\nwant %s", got.raw, want(got.ID))
					}
					id := r.publish(t, `{`+fields)
					if got := nextFrame(t, sub); got.raw != want(id) {
						t.Errorf("published over HTTP:\ngot  %s\nwant %s", got.raw, want(id))
					}
				})
			}
		}
	})
}

// TestRESTPublishRefusals: every way a publish can be wrong has its status, and
// none of them reaches a subscriber or counts as published. Credentials are
// checked before the body is read, so only somebody who has a key can make the
// server take one in.
func TestRESTPublishRefusals(t *testing.T) {
	logs := captureLogs(t)
	r := newPublishRig(t, nil)
	sub := r.subscribe(t, "public-room", "_wirefan-stats")
	const good = `{"channel":"public-room","data":1}`

	ctx := context.Background()
	keyID, secret, _ := strings.Cut(r.creds, ":")
	revoked, _ := r.deps.Store.CreateKey(ctx, "revoked", auth.HashSecret(secret))
	if err := r.deps.Store.RevokeKey(ctx, revoked.ID); err != nil {
		t.Fatal(err)
	}
	// Two more servers with the same channels, so that sub would hear them too.
	deps := r.deps
	deps.Store = failingLookupStore{deps.Store, errors.New("disk I/O error")}
	unreadable, draining := New(Config{}, deps), New(Config{}, deps)
	draining.health.SetDraining(true)

	before := countPublishes(t)
	check := func(name string, s *Server, authz, body string, status int, text string) {
		t.Run(name, func(t *testing.T) {
			reader := strings.NewReader(body)
			req := httptest.NewRequest("POST", "/v1/publish", reader)
			req.Header.Set("Authorization", authz)
			rec := httptest.NewRecorder()
			s.mux.ServeHTTP(rec, req)
			if got := strings.TrimSpace(rec.Body.String()); rec.Code != status || got != text {
				t.Errorf("got %d %q, want %d %q", rec.Code, got, status, text)
			}
			if status != http.StatusBadRequest && reader.Len() != len(body) {
				t.Error("the body was read, and the answer does not depend on it")
			}
		})
	}

	for _, tc := range []struct {
		name   string
		s      *Server
		authz  string
		status int
		text   string
	}{
		// Shutdown comes first: this server cannot read its key store either.
		{"draining", draining, "Bearer " + r.creds, http.StatusServiceUnavailable, "draining"},
		{"unreadable key store", unreadable, "Bearer " + r.creds, http.StatusServiceUnavailable, "key store unavailable"},
		{"no credentials", r.s, "", http.StatusUnauthorized, "bad credentials"},
		{"no colon", r.s, "Bearer " + keyID, http.StatusUnauthorized, "bad credentials"},
		{"wrong secret", r.s, "Bearer " + keyID + ":not-the-secret", http.StatusUnauthorized, "bad credentials"},
		{"unknown key", r.s, "Bearer 01J8Z4Q0M3W6B9XKAV5T2C7RPD:" + secret, http.StatusUnauthorized, "bad credentials"},
		{"revoked key", r.s, "Bearer " + revoked.ID + ":" + secret, http.StatusUnauthorized, "bad credentials"},
	} {
		check(tc.name, tc.s, tc.authz, good, tc.status, tc.text)
	}

	const malformed = "body must be a JSON object with only channel and data"
	for _, tc := range []struct{ name, body, text string }{
		{"data that is not UTF-8", "{\"channel\":\"public-room\",\"data\":\"\xff\"}", "body is not valid UTF-8"},
		{"channel that is not UTF-8", "{\"channel\":\"public-room\xff\"}", "body is not valid UTF-8"},
		{"empty body", ``, malformed},
		{"cut short", `{"channel":"public-room","data":1`, malformed},
		{"array", `["public-room",1]`, malformed},
		{"channel that is a number", `{"channel":1}`, malformed},
		{"two objects", good + good, malformed},
		{"text after the object", good + `x`, malformed},
		{"unknown field", `{"channel":"public-room","data":1,"exclude_socket_id":"` + testSocketID + `"}`, malformed},
		{"no channel", `{"data":1}`, "channel name is empty"},
		{"null", `null`, "channel name is empty"},
		{"channel that is too long", `{"channel":"` + strings.Repeat("a", 129) + `"}`, "channel name exceeds 128 bytes"},
		{"control character in the channel", `{"channel":"public-room\n"}`, "channel name contains control character"},
		{"stats channel", `{"channel":"_wirefan-stats","data":1}`, "channel name reserved for server use"},
	} {
		check(tc.name, r.s, "Bearer "+r.creds, tc.body, http.StatusBadRequest, "bad request: "+tc.text)
	}

	// A socket gets its frames in the order they were published, so an event from
	// any of those would come before this one.
	id := r.publish(t, good+"\n")
	if got := nextFrame(t, sub); got.ID != id {
		t.Errorf("a refused publish was sent to a subscriber: %s", got.raw)
	}
	if got, want := countPublishes(t).since(before), (publishCounts{published: 1, broadcasts: 1}); got != want {
		t.Errorf("the metrics went up by %+v, want %+v", got, want)
	}
	if out := logs.String(); strings.Count(out, "\n") != 1 || !strings.Contains(out, "disk I/O error") {
		t.Errorf("only the key store failure should be logged; log output: %q", out)
	}
}

// readerFunc is a function that is called as an io.Reader.
type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// postLate sends a POST whose body arrives in two halves. It runs between when
// the server has read the first and asks for the second.
func (r *publishRig) postLate(ctx context.Context, path, creds, body string, between func()) (status int, text string) {
	half := len(body) / 2
	pause := readerFunc(func([]byte) (int, error) { between(); return 0, io.EOF })
	req := httptest.NewRequestWithContext(ctx, "POST", path,
		io.MultiReader(strings.NewReader(body[:half]), pause, strings.NewReader(body[half:])))
	req.Header.Set("Authorization", "Bearer "+creds)
	rec := httptest.NewRecorder()
	r.s.mux.ServeHTTP(rec, req)
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

// lookupStore is a Store whose lookups fail once it is broken, and for a request
// that has ended, as those of the SQLite store do.
type lookupStore struct {
	store.Store
	broken atomic.Bool
}

func (s *lookupStore) LookupKey(ctx context.Context, id string) (store.Key, error) {
	if s.broken.Load() {
		return store.Key{}, errors.New("disk I/O error")
	}
	if err := ctx.Err(); err != nil {
		return store.Key{}, err
	}
	return s.Store.LookupKey(ctx, id)
}

// TestKeyStoppedWhileBodyArrives: whoever sends a request decides when its body
// arrives. A key that was good when the request began can have been stopped by
// then, and must not be good for it any more. Otherwise somebody with a leaked
// secret could hold requests open and go on with them after the operator has
// acted. A key store that cannot be read by then still says nothing about the key.
func TestKeyStoppedWhileBodyArrives(t *testing.T) {
	captureLogs(t)
	ctx := context.Background()
	var keys lookupStore
	r := newPublishRig(t, func(d *Deps) { keys.Store, d.Store = d.Store, &keys })
	sub := r.subscribe(t, "private-room")

	for path, body := range map[string]string{
		"/v1/publish":   `{"channel":"private-room","data":"late"}`,
		"/v1/auth/sign": `{"channel":"private-room","socket_id":"` + testSocketID + `"}`,
	} {
		for name, tc := range map[string]struct {
			between func(id string)
			status  int
			text    string
		}{
			"revoked":         {func(id string) { r.admin("DELETE", "/v1/keys/"+id, "") }, http.StatusUnauthorized, "bad credentials"},
			"new secret":      {func(id string) { r.admin("POST", "/v1/keys/"+id+"/rotate?grace=0", "") }, http.StatusUnauthorized, "bad credentials"},
			"key store fails": {func(string) { keys.broken.Store(true) }, http.StatusServiceUnavailable, "key store unavailable"},
		} {
			t.Run(path+"/"+name, func(t *testing.T) {
				k, err := keys.CreateKey(ctx, "leaked", auth.HashSecret("leaked-secret"))
				if err != nil {
					t.Fatal(err)
				}
				status, text := r.postLate(ctx, path, k.ID+":leaked-secret", body, func() { tc.between(k.ID) })
				keys.broken.Store(false)
				if status != tc.status || text != tc.text {
					t.Errorf("got %d %q, want %d %q", status, text, tc.status, tc.text)
				}
			})
		}
	}

	// An event from any of those would come before this one.
	id := r.publish(t, `{"channel":"private-room","data":"real"}`)
	if got := nextFrame(t, sub); got.ID != id {
		t.Errorf("a stopped key still published: %s", got.raw)
	}
}

// TestRESTPublishCallerHangsUp: an app server does not have to wait for the
// answer. Once its request is in, the event goes out, although net/http then ends
// the context of the request.
func TestRESTPublishCallerHangsUp(t *testing.T) {
	r := newPublishRig(t, func(d *Deps) { d.Store = &lookupStore{Store: d.Store} })
	sub := r.subscribe(t, "public-room")
	ctx, hangUp := context.WithCancel(context.Background())
	defer hangUp()
	status, text := r.postLate(ctx, "/v1/publish", r.creds, `{"channel":"public-room","data":1}`, hangUp)
	if status != http.StatusAccepted {
		t.Fatalf("got %d %q, want 202", status, text)
	}
	if got := nextFrame(t, sub); got.Type != "event" {
		t.Errorf("the subscriber got %s, want the event", got.raw)
	}
}

// TestRESTPublishBodyLimit: the body of a publish may be as long as a message on
// a socket, which --max-frame-bytes sets.
func TestRESTPublishBodyLimit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flag  int
		limit int
	}{
		{"default", 0, 65536},
		{"lowered", 2000, 2000},
		{"raised", 200_000, 200_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newPublishRig(t, func(d *Deps) { d.Limits.MaxFrameBytes = tc.flag })
			sub := r.subscribe(t, "public-room")
			const head, tail = `{"channel":"public-room","data":"`, `"}`
			body := func(size int) string {
				return head + strings.Repeat("x", size-len(head)-len(tail)) + tail
			}
			_, text := r.refuse(t, r.creds, body(tc.limit+1), http.StatusRequestEntityTooLarge)
			if want := fmt.Sprintf("body exceeds %d bytes", tc.limit); text != want {
				t.Errorf("%d bytes: got %q, want %q", tc.limit+1, text, want)
			}
			id := r.publish(t, body(tc.limit))
			if got := nextFrame(t, sub); got.ID != id || len(got.Data) != tc.limit-len(head)-len(tail)+2 {
				t.Errorf("%d bytes: got event %s with %d bytes of data, want %s with all of it", tc.limit, got.ID, len(got.Data), id)
			}
		})
	}
}

// TestRESTPublishRateLimit: a publish comes out of the budget its API key shares
// with every socket on it, and out of no other limit. A request that is refused
// before that costs nothing. That matters most for a wrong secret, because
// everybody can read the key id in a web page and could use up the budget with it.
func TestRESTPublishRateLimit(t *testing.T) {
	r := newPublishRig(t, func(d *Deps) {
		d.RateLimit = budget(t, 2)
		d.KeyIPLimit = budget(t, 1)
	})
	const good = `{"channel":"public-room","data":1}`
	// This socket is on the key that publishes. Its subscribe takes one of the
	// two requests, and all that the limit for its address has.
	r.keyID, _, _ = strings.Cut(r.creds, ":")
	r.subscribe(t, "public-room")
	before := countPublishes(t)

	r.refuse(t, r.keyID+":not-the-secret", good, http.StatusUnauthorized)
	r.refuse(t, r.creds, `{"channel":"`+strings.Repeat("a", 65536)+`"}`, http.StatusRequestEntityTooLarge)
	r.refuse(t, r.creds, `{"channel":""}`, http.StatusBadRequest)
	r.publish(t, good)
	header, text := r.refuse(t, r.creds, good, http.StatusTooManyRequests)
	if after := header.Get("Retry-After"); after != "1" || text != "too many publishes for this API key" {
		t.Errorf("over the limit: got %q and Retry-After %q", text, after)
	}
	want := publishCounts{published: 1, broadcasts: 1, refused: 1, refusedAll: 1}
	if got := countPublishes(t).since(before); got != want {
		t.Errorf("the metrics went up by %+v, want %+v", got, want)
	}
}

// TestRESTPublishWithoutSubscribers: a publish to a channel nobody is on is
// accepted and counted, but it does not create the channel. Otherwise one key
// could fill the registry with names nobody ever subscribes to.
func TestRESTPublishWithoutSubscribers(t *testing.T) {
	eachBackend(t, func(t *testing.T, use func(*Deps)) {
		r := newPublishRig(t, use)
		before := countPublishes(t)
		r.publish(t, `{"channel":"public-nobody","data":1}`)
		if n := r.deps.Registry.Len(); n != 0 {
			t.Errorf("the registry has %d channels, want none", n)
		}
		if got, want := countPublishes(t).since(before), (publishCounts{published: 1}); got != want {
			t.Errorf("the metrics went up by %+v, want %+v", got, want)
		}
	})
}

// TestRESTPublishWhileChannelsComeAndGo: from the moment a subscribe is acked, a
// publish over HTTP reaches that subscriber, although other clients keep joining
// and leaving the same channel and the registry is swept all the time. The race
// detector watches the rest.
func TestRESTPublishWhileChannelsComeAndGo(t *testing.T) {
	eachBackend(t, func(t *testing.T, use func(*Deps)) {
		const clients, rounds = 4, 50
		r := newPublishRig(t, func(d *Deps) {
			use(d)
			d.RateLimit = budget(t, 1<<20)
			d.Limits.MaxChannelsPerConn = 4096 // a conn may send as many subscribes at once
		})

		// round joins channel on c, publishes to it over HTTP, waits for that event
		// and leaves again. It skips the events the other clients cause.
		round := func(c *websocket.Conn, channel string) error {
			until := func(done func(frame) bool) error {
				for {
					f, err := readFrame(c)
					if err != nil || done(f) {
						return err
					}
					if f.Type == "error" && f.Code != "SUBSCRIBE_FAILED" {
						return errors.New(f.raw)
					}
					// It lost to the sweep three times in a row, which it may.
					if f.Type == "error" {
						if err := request(c, `{"type":"subscribe","channel":"`+channel+`"}`); err != nil {
							return err
						}
					}
				}
			}
			if err := request(c, `{"type":"subscribe","channel":"`+channel+`"}`); err != nil {
				return err
			}
			if err := until(func(f frame) bool { return f.Type == "subscribed" }); err != nil {
				return err
			}
			id, err := r.try(`{"channel":"` + channel + `","data":1}`)
			if err != nil {
				return err
			}
			if err := until(func(f frame) bool { return f.ID == id }); err != nil {
				return fmt.Errorf("waiting for event %s: %w", id, err)
			}
			if err := request(c, `{"type":"unsubscribe","channel":"`+channel+`"}`); err != nil {
				return err
			}
			return until(func(f frame) bool { return f.Type == "unsubscribed" })
		}

		stop, sweeper := make(chan struct{}), sync.WaitGroup{}
		sweeper.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					registry.Sweep(r.deps.Registry)
					runtime.Gosched() // or the clients wait for it on a single CPU
				}
			}
		})
		var running sync.WaitGroup
		for i := range clients {
			c := r.subscribe(t)
			channel := fmt.Sprintf("public-%d", i%2)
			running.Go(func() {
				for n := range rounds {
					if err := round(c, channel); err != nil {
						t.Errorf("client %d, round %d: %v", i, n, err)
						return
					}
				}
			})
		}
		running.Wait()
		close(stop)
		sweeper.Wait()

		registry.Sweep(r.deps.Registry)
		if n := r.deps.Registry.Len(); n != 0 {
			t.Errorf("%d channels are left after everybody has gone", n)
		}
	})
}

// TestRESTPublishBurstReachesReader: all that one key may send at once, from
// requests that do not wait for each other, reaches a subscriber that is reading
// and leaves it connected. The events of publishers that do wait for each answer
// arrive in the order they were sent.
func TestRESTPublishBurstReachesReader(t *testing.T) {
	eachBackend(t, func(t *testing.T, use func(*Deps)) {
		const publishers, each = 20, 10 // 200, the default burst
		r := newPublishRig(t, use)
		sub := r.subscribe(t, "public-room")

		type sent struct{ publisher, n int }
		var mu sync.Mutex
		accepted := map[string]sent{}
		var running sync.WaitGroup
		for p := range publishers {
			running.Go(func() {
				for n := range each {
					id, err := r.try(fmt.Sprintf(`{"channel":"public-room","data":[%d,%d]}`, p, n))
					if err != nil {
						t.Error(err)
						return
					}
					mu.Lock()
					accepted[id] = sent{p, n}
					mu.Unlock()
				}
			})
		}

		received := map[string]sent{}
		next := map[int]int{} // by publisher, the number its next event should have
		for range publishers * each {
			got := nextFrame(t, sub)
			var data [2]int
			if err := json.Unmarshal(got.Data, &data); err != nil {
				t.Fatalf("got %s: %v", got.raw, err)
			}
			p, n := data[0], data[1]
			if n != next[p] {
				t.Errorf("event %d of publisher %d came when %d was due", n, p, next[p])
			}
			next[p] = n + 1
			received[got.ID] = sent{p, n}
		}
		running.Wait()
		for id, want := range accepted {
			if got, ok := received[id]; !ok || got != want {
				t.Errorf("event %s was accepted as %v and received as %v (%t)", id, want, got, ok)
			}
		}
		if len(accepted) != publishers*each {
			t.Errorf("%d publishes got an id of their own, want %d", len(accepted), publishers*each)
		}

		if err := request(sub, `{"type":"unsubscribe","channel":"public-room"}`); err != nil {
			t.Fatal(err)
		}
		if got := nextFrame(t, sub); got.Type != "unsubscribed" {
			t.Errorf("after the burst: got %s, want an ack", got.raw)
		}
		r.refuse(t, r.creds, `{"channel":"public-room"}`, http.StatusTooManyRequests) // that was the whole burst
	})
}
