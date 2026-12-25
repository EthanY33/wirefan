package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/EthanY33/wirefan/internal/conn"
	"github.com/EthanY33/wirefan/internal/metrics"
	"github.com/EthanY33/wirefan/internal/server"
	"github.com/coder/websocket"
	dto "github.com/prometheus/client_model/go"
)

func TestRunReturnsOnContextCancel(t *testing.T) {
	// :0 picks an ephemeral port — avoids "address already in use" when the
	// developer happens to have something on :8080, and prevents collision
	// between parallel test runs.
	cfg := appConfig{
		srv: server.Config{
			Addr:           "127.0.0.1:0",
			AdminAddr:      "127.0.0.1:0",
			AllowedOrigins: []string{"*"},
		},
		store:    "memory",
		registry: "sync-map",
		fanout:   "per-conn",
	}
	t.Setenv("WIREFAN_STATE_DIR", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("run did not return within 2s of ctx cancel")
	}
}

func TestParseFlagsRejectsMissingOrigins(t *testing.T) {
	if _, err := parseFlags([]string{}); err == nil {
		t.Fatal("expected error when --allowed-origins is missing")
	}
}

func TestParseFlagsRejectsStarWithoutDev(t *testing.T) {
	if _, err := parseFlags([]string{"--allowed-origins=*"}); err == nil {
		t.Fatal("expected error when --allowed-origins=* without --dev")
	}
}

func TestParseFlagsAcceptsExplicitOrigin(t *testing.T) {
	cfg, err := parseFlags([]string{"--allowed-origins=https://example.com"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.srv.AllowedOrigins) != 1 || cfg.srv.AllowedOrigins[0] != "https://example.com" {
		t.Fatalf("unexpected origins: %v", cfg.srv.AllowedOrigins)
	}
}

func TestParseFlagsStoreDefaultsAndValidation(t *testing.T) {
	cfg, err := parseFlags([]string{"--dev", "--allowed-origins=*"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.store != "sqlite" {
		t.Fatalf("default store = %q, want sqlite", cfg.store)
	}
	if cfg.dbPath != "" {
		t.Fatalf("default db path = %q, want empty (resolved at open time)", cfg.dbPath)
	}
	cfg, err = parseFlags([]string{"--dev", "--allowed-origins=*", "--store=memory", "--db-path=/tmp/x.db"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.store != "memory" || cfg.dbPath != "/tmp/x.db" {
		t.Fatalf("got store=%q dbPath=%q", cfg.store, cfg.dbPath)
	}
	if _, err := parseFlags([]string{"--dev", "--allowed-origins=*", "--store=bogus"}); err == nil {
		t.Fatal("expected error for --store=bogus")
	}
}

func TestParseFlagsRegistryFanoutDefaultsAndValidation(t *testing.T) {
	cfg, err := parseFlags([]string{"--dev", "--allowed-origins=*"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.registry != "sync-map" || cfg.fanout != "per-conn" {
		t.Fatalf("defaults: registry=%q fanout=%q, want sync-map/per-conn", cfg.registry, cfg.fanout)
	}
	cfg, err = parseFlags([]string{"--dev", "--allowed-origins=*", "--registry=sharded", "--fanout=sharded"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.registry != "sharded" || cfg.fanout != "sharded" {
		t.Fatalf("got registry=%q fanout=%q", cfg.registry, cfg.fanout)
	}
	if _, err := parseFlags([]string{"--dev", "--allowed-origins=*", "--registry=bogus"}); err == nil {
		t.Fatal("expected error for --registry=bogus")
	}
	if _, err := parseFlags([]string{"--dev", "--allowed-origins=*", "--fanout=bogus"}); err == nil {
		t.Fatal("expected error for --fanout=bogus")
	}
}

// TestRunBootsWithShardedSelections exercises the full wiring path for the
// non-default implementations, including fanout worker teardown on cancel.
func TestRunBootsWithShardedSelections(t *testing.T) {
	t.Setenv("WIREFAN_STATE_DIR", t.TempDir())
	cfg := appConfig{
		srv: server.Config{
			Addr:           "127.0.0.1:0",
			AdminAddr:      "",
			AllowedOrigins: []string{"*"},
		},
		store:    "memory",
		registry: "sharded",
		fanout:   "sharded",
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("run did not return within 2s of ctx cancel")
	}
}

// TestParseFlagsSlowConsumerPolicy: a client that falls behind is disconnected,
// as in 1.0, unless the operator picks a drop policy. Any other value is
// refused, an empty one too: it is what a variable that is not set leaves.
func TestParseFlagsSlowConsumerPolicy(t *testing.T) {
	parse := func(args ...string) (conn.Policy, error) {
		cfg, err := parseFlags(append([]string{"--allowed-origins=https://example.com"}, args...))
		if err != nil {
			return nil, err
		}
		return newPolicy(cfg.policy)
	}
	if got, err := parse(); err != nil || got != (conn.PolicyDisconnect{}) {
		t.Errorf("without the flag: got %T and error %v, want PolicyDisconnect", got, err)
	}
	for value, want := range map[string]conn.Policy{
		"disconnect":  conn.PolicyDisconnect{},
		"drop-oldest": conn.PolicyDropOldest{},
		"drop-newest": conn.PolicyDropNewest{},
	} {
		if got, err := parse("--slow-consumer-policy=" + value); err != nil || got != want {
			t.Errorf("%q: got %T and error %v, want %T", value, got, err, want)
		}
	}
	for _, value := range []string{"", "drop_oldest", "Disconnect", "block"} {
		_, err := parse("--slow-consumer-policy=" + value)
		if want := "--slow-consumer-policy must be disconnect, drop-oldest or drop-newest"; err == nil || err.Error() != want {
			t.Errorf("%q: got error %v, want %q", value, err, want)
		}
	}

	// The other tests build an appConfig by hand and name no policy.
	if got, err := newPolicy(""); err != nil || got != (conn.PolicyDisconnect{}) {
		t.Errorf("an appConfig without a policy: got %T and error %v, want PolicyDisconnect", got, err)
	}
	if got, err := newPolicy("block"); err == nil {
		t.Errorf("newPolicy accepted %q and returned %T", "block", got)
	}
}

// TestParseFlagsLimits: without a flag every limit is what 1.0 had built in, a
// flag changes its own limit and no other, and a value outside its range is
// refused by name.
func TestParseFlagsLimits(t *testing.T) {
	parse := func(args ...string) (conn.Limits, error) {
		cfg, err := parseFlags(append([]string{"--allowed-origins=https://example.com"}, args...))
		return cfg.limits, err
	}
	defaults := conn.Limits{
		KeyRate:                  100,
		KeyBurst:                 200,
		ConnPublishRate:          50,
		ConnPublishBurst:         100,
		MaxChannelsPerConn:       64,
		MaxSubscribersPerChannel: 10000,
		MaxFrameBytes:            65536,
	}
	if got, err := parse(); err != nil || got != defaults {
		t.Errorf("without a flag: got %+v and error %v, want %+v", got, err, defaults)
	}

	for _, f := range []struct {
		name     string
		field    func(*conn.Limits) *int
		min, max int
	}{
		{"key-rate", func(l *conn.Limits) *int { return &l.KeyRate }, 1, 1000000},
		{"key-burst", func(l *conn.Limits) *int { return &l.KeyBurst }, 1, 4096},
		{"conn-publish-rate", func(l *conn.Limits) *int { return &l.ConnPublishRate }, 1, 1000000},
		{"conn-publish-burst", func(l *conn.Limits) *int { return &l.ConnPublishBurst }, 1, 4096},
		{"max-channels-per-conn", func(l *conn.Limits) *int { return &l.MaxChannelsPerConn }, 1, 4096},
		{"max-subscribers-per-channel", func(l *conn.Limits) *int { return &l.MaxSubscribersPerChannel }, 1, 1000000},
		{"max-frame-bytes", func(l *conn.Limits) *int { return &l.MaxFrameBytes }, 1024, 1048576},
	} {
		t.Run(f.name, func(t *testing.T) {
			for _, n := range []int{f.min, f.max} {
				want := defaults
				*f.field(&want) = n
				if got, err := parse(fmt.Sprintf("--%s=%d", f.name, n)); err != nil || got != want {
					t.Errorf("%d: got %+v and error %v, want %+v", n, got, err, want)
				}
			}
			// 0 means the default inside the server, but it is not a value an
			// operator can ask for.
			for _, n := range []int{f.min - 1, f.max + 1, 0, -1} {
				_, err := parse(fmt.Sprintf("--%s=%d", f.name, n))
				if want := fmt.Sprintf("--%s must be from %d to %d", f.name, f.min, f.max); err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("%d: got error %v, want one that says %q", n, err, want)
				}
			}
		})
	}
}

// TestParseKeyIPLimit: the per-address limit is off unless a rate is set, and
// a value that cannot be used is a warning that names the variable, never a
// server that does not start.
func TestParseKeyIPLimit(t *testing.T) {
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs) // where slog writes by default
	t.Cleanup(func() { log.SetOutput(prev) })

	const rateVar, burstVar = "WIREFAN_KEY_IP_RATE", "WIREFAN_KEY_IP_BURST"
	for _, tc := range []struct {
		name, rawRate, rawBurst string
		rate, burst             int
		warning                 string // the start of the warning, or "" for none
	}{
		{"both unset", "", "", 0, 0, ""},
		{"rate only", "20", "", 20, 40, ""},
		{"both set", "20", "64", 20, 64, ""},
		{"spaces around both", " 20 ", " 64 ", 20, 64, ""},
		{"burst only", "", "64", 0, 0, burstVar + " does nothing"},
		{"rate is a word", "lots", "64", 0, 0, "invalid " + rateVar},
		{"rate is a fraction", "0.5", "64", 0, 0, "invalid " + rateVar},
		{"rate is zero", "0", "64", 0, 0, "invalid " + rateVar},
		{"rate is negative", "-20", "64", 0, 0, "invalid " + rateVar},
		{"twice the rate does not fit", "1073741824", "", 0, 0, "invalid " + rateVar},
		{"burst is a word", "20", "lots", 20, 40, "invalid " + burstVar},
		{"burst is zero", "20", "0", 20, 40, "invalid " + burstVar},
		{"burst is negative", "20", "-64", 20, 40, "invalid " + burstVar},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			rate, burst := parseKeyIPLimit(tc.rawRate, tc.rawBurst)
			if rate != tc.rate || burst != tc.burst {
				t.Errorf("got rate %d and burst %d, want %d and %d", rate, burst, tc.rate, tc.burst)
			}
			if got := logs.String(); (got != "") != (tc.warning != "") || !strings.Contains(got, tc.warning) {
				t.Errorf("logged %q, want %q", got, tc.warning)
			}
		})
	}
}

// serveFlags runs a server with the given flags, and with listeners and an
// in-memory key store of its own. It mints an API key there and returns a func
// that opens a connection with it.
func serveFlags(t *testing.T, flags ...string) func() *websocket.Conn {
	t.Helper()
	t.Setenv("WIREFAN_STATE_DIR", t.TempDir())
	t.Setenv("WIREFAN_ADMIN_TOKEN", "test-admin-token")
	pubAddr, admAddr := freeAddr(t), freeAddr(t)
	cfg, err := parseFlags(append([]string{
		"--allowed-origins=https://example.com", "--store=memory", "--listen=" + pubAddr, "--admin-addr=" + admAddr,
	}, flags...))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	waitHealthy(t, pubAddr)

	req, err := http.NewRequest(http.MethodPost, "http://"+admAddr+"/v1/keys", strings.NewReader(`{"name":"t"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer test-admin-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("mint key: %v", err)
	}
	var key struct {
		ID string `json:"id"`
	}
	err = json.NewDecoder(resp.Body).Decode(&key)
	_ = resp.Body.Close()
	if err != nil || key.ID == "" {
		t.Fatalf("mint key: status %d, id %q, err %v", resp.StatusCode, key.ID, err)
	}

	return func() *websocket.Conn {
		t.Helper()
		c, _, err := websocket.Dial(ctx, "ws://"+pubAddr+"/v1/connect?key="+key.ID, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = c.CloseNow() })
		if _, _, err := c.Read(ctx); err != nil {
			t.Fatalf("hello: %v", err)
		}
		return c
	}
}

// TestLimitFlagsReachConns sets every limit flag and has clients run into each
// limit. A flag that is parsed and then not passed on would do nothing.
func TestLimitFlagsReachConns(t *testing.T) {
	const maxFrame = 1024
	dial := serveFlags(t,
		"--max-channels-per-conn=2", "--max-subscribers-per-channel=1", fmt.Sprintf("--max-frame-bytes=%d", maxFrame),
		"--conn-publish-rate=1", "--conn-publish-burst=3", "--key-rate=1", "--key-burst=20")
	a, b := dial(), dial()
	ctx := context.Background()

	// Both rates let one more through each second, so the server would have to
	// spend half a minute on one of the floods before it refused none.
	const flood = 60
	for _, step := range []struct {
		client       *websocket.Conn
		typ, channel string
		times        int
		want, rest   string // the type or error code of the answer, and of the others in a flood
	}{
		{a, "subscribe", "public-1", 1, "subscribed", ""},
		{a, "subscribe", "public-2", 1, "subscribed", ""},
		{a, "subscribe", "public-3", 1, "LIMIT_CHANNELS", ""},
		{b, "subscribe", "public-1", 1, "LIMIT_SUBSCRIBERS", ""},
		{a, "publish", "public-1", flood, "RATE_LIMITED_CONN", "event"},
		{b, "unsubscribe", "public-1", flood, "RATE_LIMITED", "unsubscribed"},
	} {
		request := fmt.Sprintf(`{"type":%q,"channel":%q}`, step.typ, step.channel)
		for i := 0; i < step.times; i++ {
			if err := step.client.Write(ctx, websocket.MessageText, []byte(request)); err != nil {
				t.Fatalf("%s: %v", request, err)
			}
		}
		got := map[string]int{}
		for i := 0; i < step.times; i++ {
			_, raw, err := step.client.Read(ctx)
			var reply struct{ Type, Code string }
			if err == nil {
				err = json.Unmarshal(raw, &reply)
			}
			if err != nil {
				t.Fatalf("answer to %s: %v", request, err)
			}
			if reply.Type == "error" {
				reply.Type = reply.Code
			}
			got[reply.Type]++
		}
		if got[step.want] == 0 || got[step.want]+got[step.rest] != step.times {
			t.Fatalf("%d times %s: got %v, want %s", step.times, request, got, step.want)
		}
	}

	// One byte over, so that the server reads all of it before it closes. Data it
	// left unread could reset the connection and lose the close frame.
	if err := a.Write(ctx, websocket.MessageText, bytes.Repeat([]byte("x"), maxFrame+1)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Read(ctx); websocket.CloseStatus(err) != websocket.StatusMessageTooBig {
		t.Fatalf("a message of %d bytes: got %v, want close code 1009", maxFrame+1, err)
	}
}

// TestSlowConsumerPolicyReachesConns: a policy that is parsed and then not passed
// on would change nothing. The client here publishes to itself and never reads,
// so once every buffer on the way is full the server has to drop a message, and
// the counter tells which policy did it.
func TestSlowConsumerPolicyReachesConns(t *testing.T) {
	dial := serveFlags(t, "--slow-consumer-policy=drop-newest", "--max-frame-bytes=1048576")
	dropped := func(reason string) float64 {
		var m dto.Metric
		if err := metrics.Dropped.WithLabelValues(reason).Write(&m); err != nil {
			t.Fatal(err)
		}
		return m.GetCounter().GetValue()
	}
	newest, disconnected := dropped("drop_newest"), dropped("slow_consumer")

	ctx := context.Background()
	event := `{"type":"publish","channel":"public-x","data":"` + strings.Repeat("x", 1_000_000) + `"}`
	var c *websocket.Conn
	// Four events fill the send queue, and a few more the socket buffers.
	for i := 0; dropped("drop_newest") == newest; i++ {
		if n := dropped("slow_consumer") - disconnected; n != 0 || i == 100 {
			t.Fatalf("after %d events of 1 MB, none of them read: %v dropped as slow_consumer and 0 as drop_newest", i, n)
		}
		message := event
		if c == nil {
			c, message = dial(), `{"type":"subscribe","channel":"public-x"}`
		}
		if err := c.Write(ctx, websocket.MessageText, []byte(message)); err != nil {
			// The server closes a client that takes nothing for 10 s, whatever the
			// policy. On a machine that slow, start over.
			c = nil
		}
	}
}

// TestKeyIPLimitReachesConns sets the per-address limit the way an operator
// does and checks that it applies to a connected client.
func TestKeyIPLimitReachesConns(t *testing.T) {
	t.Setenv("WIREFAN_KEY_IP_RATE", "1")
	t.Setenv("WIREFAN_KEY_IP_BURST", "5")
	c := serveFlags(t)()
	ctx := context.Background()

	// Inside the limits of the conn and of the key, so only the per-address
	// limit can refuse any. It lets one more through each second, so the server
	// would have to spend most of a minute on these before it refused none.
	const sent = 60
	for i := 0; i < sent; i++ {
		if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"unsubscribe","channel":"public-x"}`)); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	refused := 0
	for i := 0; i < sent; i++ {
		_, reply, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("reply %d: %v", i, err)
		}
		if bytes.Contains(reply, []byte("too many requests from this address for this API key")) {
			refused++
		}
	}
	if admitted := sent - refused; refused == 0 || admitted < 5 {
		t.Fatalf("%d of %d requests from one address at once were admitted, want at least the burst of 5 and not all", admitted, sent)
	}
}

// TestKeyRateReachesConns: the floods in TestLimitFlagsReachConns are refused in
// part at any rate, so they would not notice a server that ignores --key-rate. One
// client here sends twice the burst, each request after the answer to the one
// before. That is far slower than the rate allows, so nothing may be refused, but
// far faster than the default rate allows.
func TestKeyRateReachesConns(t *testing.T) {
	c := serveFlags(t, "--key-rate=1000000", "--key-burst=1000", "--conn-publish-rate=1000000", "--conn-publish-burst=4096")()
	ctx := context.Background()
	request := `{"type":"subscribe","channel":"public-x"}`
	for i := 1; i <= 2000; i++ {
		if err := c.Write(ctx, websocket.MessageText, []byte(request)); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		_, reply, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("answer to request %d: %v", i, err)
		}
		if bytes.Contains(reply, []byte(`"type":"error"`)) {
			t.Fatalf("request %d of a key that may send 1000000 a second: %s", i, reply)
		}
		request = `{"type":"publish","channel":"public-x"}`
	}
}

// freeAddr reserves an ephemeral loopback port and releases it so the server
// under test can bind it. Small race window between Close and the server's
// Listen, acceptable for a test.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// diskWait bounds each wait that includes SQLite syncing to disk: creating the
// database on boot and closing it on shutdown. Both take milliseconds on an
// idle disk, but creating it took 12 s on one that was busy with other builds,
// so a shorter limit fails a server that is only slow. It is here to catch a
// hang, not to measure speed.
const diskWait = 30 * time.Second

func waitHealthy(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(diskWait)
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://" + addr + "/v1/health")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("server at %s never became healthy", addr)
}

// TestSQLiteKeyPersistsAcrossRestart is the headline behavior change of the
// SQLite default: mint a key via the admin API, stop the process, boot a new
// one against the same --db-path, and the key must still authenticate a
// WebSocket connect.
func TestSQLiteKeyPersistsAcrossRestart(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("WIREFAN_STATE_DIR", stateDir)
	t.Setenv("WIREFAN_ADMIN_TOKEN", "test-admin-token")
	pubAddr, admAddr := freeAddr(t), freeAddr(t)
	cfg := appConfig{
		srv: server.Config{
			Addr:           pubAddr,
			AdminAddr:      admAddr,
			AllowedOrigins: []string{"*"},
		},
		store:    "sqlite",
		dbPath:   filepath.Join(stateDir, "wirefan.db"),
		registry: "sync-map",
		fanout:   "per-conn",
	}

	// Boot #1: mint a key.
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- run(ctx1, cfg) }()
	waitHealthy(t, pubAddr)

	req, _ := http.NewRequest(http.MethodPost, "http://"+admAddr+"/v1/keys", strings.NewReader(`{"name":"persist-test"}`))
	req.Header.Set("Authorization", "Bearer test-admin-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel1()
		t.Fatalf("mint key: %v", err)
	}
	var minted struct {
		ID     string `json:"id"`
		Secret string `json:"secret"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&minted); err != nil {
		_ = resp.Body.Close()
		cancel1()
		t.Fatalf("decode mint response: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		cancel1()
		t.Fatalf("mint key status = %d", resp.StatusCode)
	}
	if minted.ID == "" {
		cancel1()
		t.Fatal("mint response has empty id")
	}

	cancel1()
	select {
	case <-done1:
	case <-time.After(diskWait):
		t.Fatal("first server did not shut down")
	}

	// Boot #2: same db path, the minted key must authenticate /v1/connect.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan error, 1)
	go func() { done2 <- run(ctx2, cfg) }()
	waitHealthy(t, pubAddr)

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer dialCancel()
	c, _, err := websocket.Dial(dialCtx, "ws://"+pubAddr+"/v1/connect?key="+minted.ID, nil)
	if err != nil {
		t.Fatalf("key minted before restart failed to authenticate after restart: %v", err)
	}
	_ = c.Close(websocket.StatusNormalClosure, "")

	cancel2()
	select {
	case <-done2:
	case <-time.After(diskWait):
		t.Fatal("second server did not shut down")
	}
}

var _ = syscall.SIGINT // keep import for later

func TestParseFlagsVersionSkipsValidation(t *testing.T) {
	// --version must work on a bare binary: no --allowed-origins, no state
	// dir, nothing opened. It short-circuits before any validation.
	cfg, err := parseFlags([]string{"--version"})
	if err != nil {
		t.Fatalf("parseFlags(--version): %v", err)
	}
	if !cfg.showVersion {
		t.Fatal("expected showVersion to be set")
	}
}

func TestBuildVersionPrefersLinkerValue(t *testing.T) {
	old := version
	t.Cleanup(func() { version = old })
	version = "v9.9.9"
	if got := buildVersion(); got != "v9.9.9" {
		t.Fatalf("buildVersion() = %q, want v9.9.9", got)
	}
}

func TestBuildVersionFallsBackWithoutLinkerValue(t *testing.T) {
	old := version
	t.Cleanup(func() { version = old })
	version = ""
	got := buildVersion()
	if got == "" || got == "(devel)" {
		t.Fatalf("buildVersion() = %q, want a module version or \"dev\"", got)
	}
}

func TestVersionLineNamesVersionAndPlatform(t *testing.T) {
	old := version
	t.Cleanup(func() { version = old })
	version = "v1.2.3"
	line := versionLine()
	for _, want := range []string{"wirefan v1.2.3", runtime.Version(), runtime.GOOS + "/" + runtime.GOARCH} {
		if !strings.Contains(line, want) {
			t.Fatalf("versionLine() = %q, missing %q", line, want)
		}
	}
}

// panicLine is the shape of what net/http prints through the log package when
// a handler panics: one message over several lines.
const panicLine = "http: panic serving 127.0.0.1:1: boom\ngoroutine 1 [running]:"

// logWith applies args as main does, logs "hello" at every level and panicLine
// through the log package, and returns the lines that came out.
func logWith(t *testing.T, args ...string) []string {
	t.Helper()
	cfg, err := parseFlags(append([]string{"--allowed-origins=https://example.com"}, args...))
	if err != nil {
		t.Fatal(err)
	}
	logger, out, flags := slog.Default(), log.Writer(), log.Flags()
	level := slog.SetLogLoggerLevel(slog.LevelInfo)
	defer func() {
		slog.SetDefault(logger)
		log.SetOutput(out)
		log.SetFlags(flags)
		slog.SetLogLoggerLevel(level)
	}()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	setupLogging(&buf, cfg)
	for _, l := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError} {
		slog.Log(context.Background(), l, "hello", "to", "you")
	}
	log.Print(panicLine)
	return strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
}

// TestLogFlags covers --log-level and --log-format. A value that is not on the
// list is refused, each level lets through itself and what is above it, text
// lines are the ones Go's default logger always printed, and with json every
// line is one JSON object. No level hides what net/http reports by itself.
func TestLogFlags(t *testing.T) {
	for _, arg := range []string{"--log-level=loud", "--log-level=INFO", "--log-level=", "--log-format=xml", "--log-format="} {
		name, _, _ := strings.Cut(arg, "=")
		if _, err := parseFlags([]string{"--allowed-origins=https://example.com", arg}); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: got error %v, want one naming %s", arg, err, name)
		}
	}

	stamp := regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} `)
	all := []string{"DEBUG", "INFO", "WARN", "ERROR"}
	for _, c := range []struct {
		args []string
		want []string
	}{
		{nil, all[1:]}, // the default
		{[]string{"--log-level=debug"}, all},
		{[]string{"--log-level=info"}, all[1:]},
		{[]string{"--log-level=warn"}, all[2:]},
		{[]string{"--log-level=error"}, all[3:]},
	} {
		t.Run("text"+strings.Join(c.args, ""), func(t *testing.T) {
			var want []string
			for _, l := range c.want {
				want = append(want, "<time> "+l+" hello to=you")
			}
			want = append(want, strings.Split("<time> "+panicLine, "\n")...)
			got := logWith(t, c.args...)
			for i := range got {
				got[i] = stamp.ReplaceAllString(got[i], "<time> ")
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("logged:\n%q\nwant:\n%q", got, want)
			}
		})
		t.Run("json"+strings.Join(c.args, ""), func(t *testing.T) {
			type line struct{ Level, Msg, To string }
			var want, got []line
			for _, l := range c.want {
				want = append(want, line{l, "hello", "you"})
			}
			want = append(want, line{"ERROR", panicLine, ""})
			for _, raw := range logWith(t, append(c.args, "--log-format=json")...) {
				var l line
				if err := json.Unmarshal([]byte(raw), &l); err != nil {
					t.Fatalf("not a JSON object: %v: %s", err, raw)
				}
				got = append(got, l)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("logged:\n%q\nwant:\n%q", got, want)
			}
		})
	}
}

// TestLogFlagsFromMain runs the program itself. TestLogFlags applies the flags
// the way main does, so it cannot tell if main does. The server fails to start
// with an address that has no port, and what it logs about that is one line.
func TestLogFlagsFromMain(t *testing.T) {
	t.Setenv("WIREFAN_STATE_DIR", t.TempDir())
	got := runProgram(t, "--allowed-origins=https://example.com", "--store=memory", "--admin-addr=", "--listen=nowhere", "--log-format=json", "--log-level=error")
	var line struct{ Level, Msg string }
	if err := json.Unmarshal([]byte(got.stderr), &line); err != nil || got.exit != 1 || line.Level != "ERROR" || line.Msg != "fatal" {
		t.Errorf("wirefan with --log-format=json --log-level=error: %+v (%v), want exit 1 and one JSON object", got, err)
	}
}

func TestParseFlagsRejectsMatchAllOriginsWithoutDev(t *testing.T) {
	for _, p := range []string{"**", "*.*", "https://*", "http://*", "ws://*", "wss://*", "*://*", "?*", "[", "https://ok.example,**"} {
		if _, err := parseFlags([]string{"--allowed-origins=" + p}); err == nil {
			t.Errorf("--allowed-origins=%s without --dev: expected error", p)
		}
		if p == "[" {
			continue // a malformed glob is rejected even with --dev
		}
		if _, err := parseFlags([]string{"--dev", "--allowed-origins=" + p}); err != nil {
			t.Errorf("--allowed-origins=%s with --dev: unexpected error: %v", p, err)
		}
	}
	for _, p := range []string{"https://example.com", "*.example.com", "https://*.example.com", "http://example.com"} {
		if _, err := parseFlags([]string{"--allowed-origins=" + p}); err != nil {
			t.Errorf("--allowed-origins=%s: unexpected error: %v", p, err)
		}
	}
}

func TestParseFlagsRejectsLeftoverArguments(t *testing.T) {
	for _, args := range [][]string{
		{"--allowed-origins", "https://a.example", "https://b.example", "--listen=127.0.0.1:8080", "--admin-addr="},
		{"--allowed-origins=https://a.example", "--dev", "false", "--listen=127.0.0.1:8080", "--admin-addr="},
	} {
		if _, err := parseFlags(args); err == nil {
			t.Errorf("parseFlags(%q): expected error for leftover argument", args)
		}
	}
	cfg, err := parseFlags([]string{"--allowed-origins=https://a.example", "--listen=127.0.0.1:8080", "--admin-addr="})
	if err != nil {
		t.Fatalf("valid args: %v", err)
	}
	if cfg.srv.Addr != "127.0.0.1:8080" || cfg.srv.AdminAddr != "" {
		t.Fatalf("unexpected cfg: %+v", cfg.srv)
	}
}
