package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/EthanY33/wirefan/internal/auth"
	"github.com/EthanY33/wirefan/internal/conn"
	"github.com/EthanY33/wirefan/internal/fanout"
	"github.com/EthanY33/wirefan/internal/hub"
	"github.com/EthanY33/wirefan/internal/ratelimit"
	"github.com/EthanY33/wirefan/internal/registry"
	"github.com/EthanY33/wirefan/internal/server"
	"github.com/EthanY33/wirefan/internal/store"
)

// asMainEnv makes the test binary run main instead of the tests.
const asMainEnv = "LOADTEST_AS_MAIN"

// TestMain lets the tests start their own binary as loadtest. They check what
// scripts/bench.sh goes by when it decides whether a run may be published: the
// exit code and the SUMMARY line of a finished process.
func TestMain(m *testing.M) {
	if os.Getenv(asMainEnv) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// testServer is wirefan's upgrade handler on a loopback port.
type testServer struct {
	url  string
	keys []string // ids of valid API keys
	hub  *hub.Hub
	acks atomic.Int64 // subscribe acks written to a socket
}

func startServer(t *testing.T, keys int, rl *ratelimit.Limiter) *testServer {
	t.Helper()
	return startServerWith(t, keys, rl, fanout.NewPerConn())
}

func startServerWith(t *testing.T, keys int, rl *ratelimit.Limiter, f fanout.Fanout) *testServer {
	t.Helper()
	t.Cleanup(rl.Close)
	s := &testServer{hub: hub.New()}
	st := store.NewMemory()
	for i := 0; i < keys; i++ {
		k, err := st.CreateKey(context.Background(), "loadtest", auth.HashSecret("unused"))
		if err != nil {
			t.Fatal(err)
		}
		s.keys = append(s.keys, k.ID)
	}
	srv := httptest.NewUnstartedServer(server.NewUpgradeHandler(server.UpgradeDeps{
		Store:          st,
		AllowedOrigins: []string{"*"},
		Registry:       registry.NewSyncMap(),
		SigningSecret:  "test-signing-secret",
		Fanout:         f,
		RateLimit:      rl,
		Policy:         conn.PolicyDisconnect{},
		Hub:            s.hub,
	}))
	srv.Listener = ackListener{srv.Listener, &s.acks}
	srv.Start()
	t.Cleanup(srv.Close)
	s.url = strings.Replace(srv.URL, "http", "ws", 1)
	return s
}

// ackListener counts the subscribe acks its connections have written. Once an
// ack is in the socket, the client reads it before anything the server sends
// later, such as a close frame.
type ackListener struct {
	net.Listener
	acks *atomic.Int64
}

func (l ackListener) Accept() (net.Conn, error) {
	nc, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return ackConn{nc, l.acks}, nil
}

type ackConn struct {
	net.Conn
	acks *atomic.Int64
}

func (c ackConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if err == nil && bytes.Contains(b, []byte(`"type":"subscribed"`)) {
		c.acks.Add(1)
	}
	return n, err
}

// result is what a finished loadtest process leaves behind.
type result struct {
	exit    int
	summary map[string]string // fields of the SUMMARY line
	output  string
}

// loadtest runs loadtest against s with the given key pool and waits for it.
func (s *testServer) loadtest(t *testing.T, keys []string, args ...string) result {
	t.Helper()
	// The runs take seconds. The limit is here to catch one that hangs.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	args = append([]string{"--addr=" + s.url, "--keys=" + strings.Join(keys, ",")}, args...)
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = append(os.Environ(), asMainEnv+"=1")
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || ctx.Err() != nil {
		t.Fatalf("loadtest did not run to its end: %v\n%s", err, out)
	}
	r := result{exit: cmd.ProcessState.ExitCode(), summary: map[string]string{}, output: string(out)}
	for _, line := range strings.Split(r.output, "\n") {
		if fields, ok := strings.CutPrefix(line, "SUMMARY "); ok {
			for _, f := range strings.Fields(fields) {
				name, value, _ := strings.Cut(f, "=")
				r.summary[name] = value
			}
		}
	}
	return r
}

// check compares the exit code and the SUMMARY fields named in want, each
// written as name=value or name>0.
func (r result) check(t *testing.T, exit int, want string) {
	t.Helper()
	if r.exit != exit {
		t.Errorf("exit code %d, want %d", r.exit, exit)
	}
	for _, w := range strings.Fields(want) {
		if name, ok := strings.CutSuffix(w, ">0"); ok {
			if n, err := strconv.Atoi(r.summary[name]); err != nil || n <= 0 {
				t.Errorf("SUMMARY has %s=%s, want it above 0", name, r.summary[name])
			}
			continue
		}
		name, value, _ := strings.Cut(w, "=")
		if r.summary[name] != value {
			t.Errorf("SUMMARY has %s=%s, want %s", name, r.summary[name], value)
		}
	}
	if t.Failed() {
		t.Logf("loadtest printed:\n%s", r.output)
	}
}

func TestCleanRunExits0(t *testing.T) {
	t.Parallel()
	s := startServer(t, 4, ratelimit.New(100, 200, time.Hour))
	r := s.loadtest(t, s.keys, "--conns=20", "--channels=4", "--rate=5", "--dur=2s", "--rampup=200ms")
	// Every event has to be in the latency figures as well.
	samples := " samples=" + r.summary["recv"]
	r.check(t, 0, "attempted=20 connected=20 dial_failed=0 sub_failed=0 died_early=0 server_errors=0 sent>0 recv>0"+samples)
}

func TestRateHasToBePositive(t *testing.T) {
	t.Parallel()
	for _, rate := range []string{"0", "-1", "1e10"} {
		r := new(testServer).loadtest(t, []string{"unused"}, "--conns=1", "--rampup=0s", "--rate="+rate)
		// A panic would exit with 2.
		if r.exit != 1 || !strings.Contains(r.output, "--rate") {
			t.Errorf("--rate=%s: exit code %d, want 1 and a message that names --rate. It printed:\n%s", rate, r.exit, r.output)
		}
	}
}

func TestNothingConnectedExits2(t *testing.T) {
	t.Parallel()
	s := startServer(t, 0, ratelimit.New(100, 200, time.Hour))
	r := s.loadtest(t, []string{"unknown"}, "--conns=2", "--dur=1s", "--rampup=0s")
	r.check(t, 2, "attempted=2 connected=0 dial_failed=2")
}

// One bad key in the pool: the other half of the conns works, and the run
// still must not pass for a clean one.
func TestSomeDialsFailedExits3(t *testing.T) {
	t.Parallel()
	s := startServer(t, 1, ratelimit.New(100, 200, time.Hour))
	r := s.loadtest(t, []string{s.keys[0], "unknown"}, "--conns=4", "--channels=1", "--dur=1s", "--rampup=0s")
	r.check(t, 3, "attempted=4 connected=2 dial_failed=2 sub_failed=0")
}

// The key's bucket holds one token and never refills, so only one of the two
// conns can subscribe. The other one is open but takes no part in the run.
func TestSomeSubscribesFailedExits3(t *testing.T) {
	t.Parallel()
	s := startServer(t, 1, ratelimit.New(0, 1, time.Hour))
	r := s.loadtest(t, s.keys, "--conns=2", "--channels=1", "--publishers=0", "--dur=1s", "--rampup=0s")
	r.check(t, 3, "attempted=2 connected=1 dial_failed=0 sub_failed=1")
}

// The key's bucket holds two tokens and never refills. The subscribe takes one
// and the first publish the other, so every later publish is refused, however
// slowly this machine gets them out.
func TestRefusedMessagesExit5(t *testing.T) {
	t.Parallel()
	s := startServer(t, 1, ratelimit.New(0, 2, time.Hour))
	r := s.loadtest(t, s.keys, "--conns=1", "--channels=1", "--publishers=1", "--rate=50", "--dur=2s", "--rampup=0s")
	r.check(t, 5, "connected=1 dial_failed=0 sub_failed=0 died_early=0 sent>0 recv>0 server_errors>0")
}

// noFanout accepts every publish and delivers none.
type noFanout struct{}

func (noFanout) Broadcast(context.Context, *registry.Channel, []byte) {}
func (noFanout) Close() error                                         { return nil }

func TestNothingReceivedExits6(t *testing.T) {
	t.Parallel()
	s := startServerWith(t, 1, ratelimit.New(100, 200, time.Hour), noFanout{})
	r := s.loadtest(t, s.keys, "--conns=1", "--channels=1", "--publishers=1", "--rate=20", "--dur=2s", "--rampup=0s")
	r.check(t, 6, "connected=1 died_early=0 sent>0 recv=0 server_errors=0")
}

// Without publishers there is nothing to receive, so that is no failure.
func TestIdleRunExits0(t *testing.T) {
	t.Parallel()
	s := startServer(t, 1, ratelimit.New(100, 200, time.Hour))
	r := s.loadtest(t, s.keys, "--conns=4", "--channels=2", "--publishers=0", "--dur=1s", "--rampup=0s")
	r.check(t, 0, "attempted=4 connected=4 dial_failed=0 sub_failed=0 died_early=0 sent=0 recv=0 server_errors=0")
}

// Two of the four conns publish and two only subscribe. All four have to be
// counted as dead: a subscriber that died unnoticed once left the exit code at
// 0 while the delivered rate was too low.
func TestServerGoneExits7(t *testing.T) {
	t.Parallel()
	s := startServer(t, 1, ratelimit.New(100, 200, time.Hour))
	go func() {
		// A conn closed before it has its ack counts as sub_failed, which is
		// exit 3, so wait until all four acks are out.
		for s.acks.Load() < 4 && t.Context().Err() == nil {
			time.Sleep(10 * time.Millisecond)
		}
		s.hub.Drain(t.Context(), 10*time.Second)
	}()
	// Longer than a run may take, so nothing but the shutdown can end it.
	r := s.loadtest(t, s.keys, "--conns=4", "--channels=1", "--dur=1m", "--rampup=0s")
	r.check(t, 7, "attempted=4 connected=4 dial_failed=0 sub_failed=0 died_early=4")
}

// The third publish blocks for 200 ms, as a write does when the server stops
// reading. The 20 that come due in the meantime have to go out right after it,
// each with the time it was due, or the stall would not show in the latencies.
func TestStalledPublisherSkipsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 495*time.Millisecond)
		defer cancel()
		start := time.Now()
		var stamps, want []time.Duration
		err := publishLoop(ctx, "stalled", 10*time.Millisecond, func(frame []byte) error {
			var publish struct{ Data struct{ T int64 } }
			if err := json.Unmarshal(frame, &publish); err != nil {
				return err
			}
			stamps = append(stamps, time.Unix(0, publish.Data.T).Sub(start))
			if len(stamps) == 3 {
				time.Sleep(200 * time.Millisecond)
			}
			return nil
		})
		if err != nil {
			t.Error(err)
		}
		for due := 10 * time.Millisecond; due < 495*time.Millisecond; due += 10 * time.Millisecond {
			want = append(want, due)
		}
		if !slices.Equal(stamps, want) {
			t.Errorf("publishes were stamped\n%v\nwant\n%v", stamps, want)
		}
	})
}

// The four latencies look alike, so one printed in another's place would pass
// for a result. Those recorded here are the upper edges of their buckets, which
// the histogram gives back exactly.
func TestReportNamesTheRightLatencies(t *testing.T) {
	lat := new(latencyHist)
	for _, s := range []struct{ n, ns int64 }{{1800, 1<<20 - 1}, {190, 1<<21 - 1}, {9, 1<<22 - 1}, {1, 1<<23 - 1}} {
		for range s.n {
			lat.record(s.ns)
		}
	}
	ctrs := new(counters)
	ctrs.connected.Store(1)
	ctrs.sent.Store(1)
	ctrs.recv.Store(2000)

	f, err := os.Create(filepath.Join(t.TempDir(), "report.txt"))
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = f
	report(ctrs, lat)
	os.Stdout = stdout
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"latency p50: 1048.6us latency p99: 2097.2us latency p999: 4194.3us latency max: 8388.6us",
		"p50_us=1048.6 p99_us=2097.2 p999_us=4194.3 max_us=8388.6 samples=2000",
	} {
		if !strings.Contains(strings.Join(strings.Fields(string(out)), " "), want) {
			t.Errorf("want %q in\n%s", want, out)
		}
	}
}
