package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/coder/websocket"
)

// newKey makes an API key on a server that startServer started.
func newKey(t *testing.T, admin string) (id, secret string) {
	t.Helper()
	got := runKeysCommand("create", "--json", "--admin-addr", admin, "--name", "app")
	var key struct{ ID, Secret string }
	if err := json.Unmarshal([]byte(got.stdout), &key); err != nil || key.ID == "" {
		t.Fatalf("create a key: %+v (%v)", got, err)
	}
	return key.ID, key.Secret
}

// runPublishCommand runs `wirefan publish` with args inside the test.
func runPublishCommand(stdin string, args ...string) cmdResult {
	var stdout, stderr bytes.Buffer
	exit := publishCommand(context.Background(), args, strings.NewReader(stdin), &stdout, &stderr)
	return cmdResult{exit, stdout.String(), stderr.String()}
}

// runTailCommand runs `wirefan tail` with args inside the test, for when it is
// going to end by itself.
func runTailCommand(args ...string) cmdResult {
	ctx, cancel := context.WithTimeout(context.Background(), diskWait)
	defer cancel()
	var stdout, stderr bytes.Buffer
	exit := tailCommand(ctx, args, &stdout, &stderr)
	return cmdResult{exit, stdout.String(), stderr.String()}
}

// lines is an output that hands every line to the test. The commands print a
// line with one Write.
type lines chan string

func (l lines) Write(b []byte) (int, error) {
	l <- string(b)
	return len(b), nil
}

func (l lines) next(t *testing.T) string {
	t.Helper()
	select {
	case line := <-l:
		return line
	case <-time.After(diskWait):
		t.Fatal("no output")
		return ""
	}
}

// tailing is a `wirefan tail` that runs while the test goes on.
type tailing struct {
	stdout, stderr lines
	interrupt      context.CancelFunc // does what Ctrl-C does
	exit           chan int
}

// startTail starts `wirefan tail` with args and returns once it is subscribed.
func startTail(t *testing.T, args ...string) *tailing {
	t.Helper()
	ctx, interrupt := context.WithTimeout(context.Background(), diskWait)
	t.Cleanup(interrupt)
	tail := &tailing{make(lines, 10), make(lines, 10), interrupt, make(chan int, 1)}
	go func() { tail.exit <- tailCommand(ctx, args, tail.stdout, tail.stderr) }()
	if line := tail.stderr.next(t); !strings.HasPrefix(line, "subscribed to ") {
		t.Fatalf("wirefan tail %q said %q, want it to be subscribed", args, line)
	}
	return tail
}

// fakeServer stands in for a server in a state that a real one cannot be put
// in on demand. It accepts WebSockets and leaves the rest to script.
func fakeServer(t *testing.T, script func(ctx context.Context, ws *websocket.Conn)) (url string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer func() { _ = ws.CloseNow() }()
		script(r.Context(), ws)
	}))
	t.Cleanup(srv.Close)
	return "ws://" + srv.Listener.Addr().String()
}

const (
	connected  = `{"type":"connected","socket_id":"01HKQ8M5YVF3T6X9N2Q1ZRWBP4","version":"v1"}`
	subscribed = `{"type":"subscribed","channel":"demo"}`
	event1     = `{"type":"event","channel":"demo","data":{"n":1},"id":"01HKQ8M9F7XPQVJZ4YCZ7G3W2A"}`
	event2     = `{"type":"event","channel":"demo","data":{"n":2},"id":"01HKQ8M9F7XPQVJZ4YCZ7G3W2B"}`
)

func say(ctx context.Context, ws *websocket.Conn, frames ...string) {
	for _, frame := range frames {
		_ = ws.Write(ctx, websocket.MessageText, []byte(frame))
	}
}

// waitUntilGone reads until the client has left.
func waitUntilGone(ctx context.Context, ws *websocket.Conn) {
	for {
		if _, _, err := ws.Read(ctx); err != nil {
			return
		}
	}
}

// TestPublishReachesTail sends a message through a real server, with either
// fanout. tail prints the event as the server sent it, apart from characters
// that a terminal could take for a command. publish prints it too, which is how
// it knows that the message went out. The data holds what a JSON encoder likes
// to rewrite on the way.
func TestPublishReachesTail(t *testing.T) {
	const data = `{"n":1.0,"html":"<b>&amp;</b>","escaped":"\u00e9\/","separator":"` + "\u2028" + `","control":"` + "~\u007f\u0080\u009b2J\u009f\u00a0" + `"}`
	printed := strings.NewReplacer("\u007f", `\u007f`, "\u0080", `\u0080`, "\u009b", `\u009b`, "\u009f", `\u009f`).Replace(data)
	for _, fanout := range []string{"per-conn", "sharded"} {
		t.Run(fanout, func(t *testing.T) {
			public, admin := startServer(t, "--fanout="+fanout)
			id, _ := newKey(t, admin)
			tail := startTail(t, "--url=ws://"+public, "--key="+id, "demo")

			got := runPublishCommand(strings.ReplaceAll(data, ",", " ,\n\t")+"\n", "--url=http://"+public+"/", "--key="+id, "demo", "-")
			line := tail.stdout.next(t)
			var event struct {
				Type, Channel, ID string
				Data              json.RawMessage
			}
			if err := json.Unmarshal([]byte(line), &event); err != nil || event.Type != "event" || event.Channel != "demo" || event.ID == "" || string(event.Data) != printed {
				t.Errorf("tail printed %q (%v), want an event on demo with %q", line, err, printed)
			}
			if got != (cmdResult{stdout: line}) {
				t.Errorf("publish: %+v, want exit 0 and the line tail printed", got)
			}

			tail.interrupt()
			if exit := <-tail.exit; exit != 0 {
				t.Errorf("tail after Ctrl-C: exit %d, want 0", exit)
			}
		})
	}
}

// TestPublishRefused: what the server says no to is a failure that shows the
// server's own words. A channel for the server's use is refused at the publish
// if clients may listen to it, and at the subscribe if not.
func TestPublishRefused(t *testing.T) {
	public, admin := startServer(t)
	id, _ := newKey(t, admin)
	for _, tc := range []struct{ key, channel, want string }{
		{id, "_wirefan-stats", "RESERVED_CHANNEL: channel name reserved for server use"},
		{id, "_mine", "RESERVED_CHANNEL: channel name reserved for server use"},
		{"no-such-key", "demo", "401 Unauthorized: invalid key"},
	} {
		if got := runPublishCommand("", "--url=ws://"+public, "--key="+tc.key, tc.channel, "1"); got.exit != 1 || got.stdout != "" || !strings.Contains(got.stderr, tc.want) {
			t.Errorf("publish on %s with key %s: %+v, want exit 1 and %q", tc.channel, tc.key, got, tc.want)
		}
	}
}

// TestTailAndPublishPrivateChannel: a channel that needs a token works with
// the key's secret in WIREFAN_KEY_SECRET. Without it both commands give up
// before they connect, and a wrong one is not repeated in the error.
func TestTailAndPublishPrivateChannel(t *testing.T) {
	public, admin := startServer(t)
	id, secret := newKey(t, admin)
	away := nobodyHome(t)
	for _, channel := range []string{"private-room", "presence-room"} {
		t.Setenv("WIREFAN_KEY_SECRET", secret)
		tail := startTail(t, "--url=ws://"+public, "--key="+id, channel)
		got := runPublishCommand("", "--url=ws://"+public, "--key="+id, channel, `"members only"`)
		if line := tail.stdout.next(t); got != (cmdResult{stdout: line}) || !strings.Contains(line, `"members only"`) {
			t.Errorf("%s: publish %+v, tail %q, want both to print the event", channel, got, line)
		}

		t.Setenv("WIREFAN_KEY_SECRET", "wrong-secret")
		got = runPublishCommand("", "--url=ws://"+public, "--key="+id, channel, "1")
		if got.exit != 1 || !strings.Contains(got.stderr, "/v1/auth/sign: 401 Unauthorized: bad credentials") || strings.Contains(got.stderr, "wrong-secret") {
			t.Errorf("%s with a wrong secret: %+v, want exit 1 and the server's answer", channel, got)
		}

		t.Setenv("WIREFAN_KEY_SECRET", "")
		for name, got := range map[string]cmdResult{
			"tail":    runTailCommand("--url=ws://"+away, "--key="+id, channel),
			"publish": runPublishCommand("", "--url=ws://"+away, "--key="+id, channel, "1"),
		} {
			if got.exit != 1 || got.stdout != "" || !strings.Contains(got.stderr, "WIREFAN_KEY_SECRET") {
				t.Errorf("%s on %s without a secret: %+v, want exit 1 and the name of the variable", name, channel, got)
			}
		}
	}
}

// TestTailLargeEvent uses a message close to the largest one the server takes, by
// default and with the highest --max-frame-bytes. The WebSocket library stops
// reading at 32 KiB on its own.
func TestTailLargeEvent(t *testing.T) {
	for _, maxFrame := range []int{64 << 10, 1 << 20} {
		t.Run(strconv.Itoa(maxFrame), func(t *testing.T) {
			public, admin := startServer(t, "--max-frame-bytes="+strconv.Itoa(maxFrame))
			id, _ := newKey(t, admin)
			tail := startTail(t, "--url=ws://"+public, "--key="+id, "demo")
			data := `"` + strings.Repeat("x", maxFrame-1024) + `"`
			got := runPublishCommand(data, "--url=ws://"+public, "--key="+id, "demo", "-")
			if got.exit != 0 || !strings.Contains(got.stdout, `"data":`+data) {
				t.Fatalf("publish: exit %d, %d bytes, stderr %q, want exit 0 and the event", got.exit, len(got.stdout), got.stderr)
			}
			if line := tail.stdout.next(t); line != got.stdout {
				t.Errorf("tail printed %d bytes, want the %d bytes of the event", len(line), len(got.stdout))
			}
		})
	}
}

// TestTailKeyRevoked: when the server ends the connection, tail fails and says
// what the server gave as the reason.
func TestTailKeyRevoked(t *testing.T) {
	public, admin := startServer(t)
	id, _ := newKey(t, admin)
	tail := startTail(t, "--url=ws://"+public, "--key="+id, "demo")
	if got := runKeysCommand("revoke", "--admin-addr", admin, id); got.exit != 0 {
		t.Fatalf("revoke: %+v", got)
	}
	if line := tail.stderr.next(t); !strings.Contains(line, "1008 key revoked") {
		t.Errorf("tail said %q, want the close code and the reason", line)
	}
	if exit := <-tail.exit; exit != 1 {
		t.Errorf("tail: exit %d, want 1", exit)
	}
}

// TestTailEveryEvent: the server adds a subscriber before it confirms the
// subscribe, so an event can come first, and tail prints it all the same. It
// skips a type of frame that only a later release knows.
func TestTailEveryEvent(t *testing.T) {
	url := fakeServer(t, func(ctx context.Context, ws *websocket.Conn) {
		say(ctx, ws, connected, event1, subscribed, `{"type":"later","message":{"code":7}}`, event2)
		_ = ws.Close(websocket.StatusGoingAway, "shutdown")
	})
	want := cmdResult{1, event1 + "\n" + event2 + "\n", "subscribed to demo\nwirefan tail: the server closed the connection: 1001 shutdown\n"}
	if got := runTailCommand("--url="+url, "--key=app", "demo"); got != want {
		t.Errorf("tail: %+v, want %+v", got, want)
	}

	var stderr bytes.Buffer
	exit := tailCommand(context.Background(), []string{"--url=" + url, "--key=app", "demo"}, brokenPipe{}, &stderr)
	if exit != 1 || !strings.Contains(stderr.String(), io.ErrClosedPipe.Error()) {
		t.Errorf("tail without a working stdout: exit %d, stderr %q, want exit 1 and the reason", exit, stderr.String())
	}
}

// TestPublishWaitsForItsEvent: an event with other data on the same channel is
// not an answer, and a message that does not come back is a failure.
func TestPublishWaitsForItsEvent(t *testing.T) {
	url := fakeServer(t, func(ctx context.Context, ws *websocket.Conn) {
		say(ctx, ws, connected)
		for _, want := range []string{`{"channel":"demo","type":"subscribe"}`, `{"channel":"demo","data":{"n":2},"type":"publish"}`} {
			if _, raw, err := ws.Read(ctx); err != nil || string(bytes.TrimSpace(raw)) != want {
				t.Errorf("the client sent %s (%v), want %s", raw, err, want)
			}
		}
		say(ctx, ws, subscribed, event1, event2)
		waitUntilGone(ctx, ws)
	})
	if got := runPublishCommand("", "--url="+url, "--key=app", "demo", `{ "n": 2 }`); got != (cmdResult{stdout: event2 + "\n"}) {
		t.Errorf("publish: %+v, want exit 0 and only its own event", got)
	}

	defer func(d time.Duration) { echoWait = d }(echoWait)
	echoWait = 100 * time.Millisecond
	url = fakeServer(t, func(ctx context.Context, ws *websocket.Conn) {
		say(ctx, ws, connected, subscribed, event1)
		waitUntilGone(ctx, ws)
	})
	if got := runPublishCommand("", "--url="+url, "--key=app", "demo", `{ "n": 2 }`); got.exit != 1 || got.stdout != "" || !strings.Contains(got.stderr, "did not come back within 100ms") {
		t.Errorf("publish without an answer: %+v, want exit 1", got)
	}
}

// TestTailOtherServer covers what can be at --url instead of a wirefan server
// that works.
func TestTailOtherServer(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()
	starts := func(frame string) (url string) {
		return fakeServer(t, func(ctx context.Context, ws *websocket.Conn) {
			say(ctx, ws, frame)
			waitUntilGone(ctx, ws)
		})
	}
	for _, tc := range []struct{ url, want string }{
		{proxy.URL, "GET " + proxy.URL + "/v1/connect?key=app: 502 Bad Gateway\n"},
		{starts(`{"type":"connected","socket_id":"01HKQ8M5YVF3T6X9N2Q1ZRWBP4","version":"v2"}`), "does not speak protocol v1"},
		{starts(`{"type":"hello","version":"v1"}`), "does not speak protocol v1"},
		{starts("hello"), `the server sent "hello"`},
	} {
		if got := runTailCommand("--url="+tc.url, "--key=app", "demo"); got.exit != 1 || !strings.Contains(got.stderr, tc.want) {
			t.Errorf("tail: %+v, want exit 1 and %q", got, tc.want)
		}
	}
	defer func(d time.Duration) { replyWait = d }(replyWait)
	replyWait = 100 * time.Millisecond
	addr := silent.Addr().String()
	if got := runTailCommand("--url=ws://"+addr, "--key=app", "demo"); got.exit != 1 || !strings.Contains(got.stderr, addr+" did not answer within 100ms") {
		t.Errorf("tail: %+v, want exit 1 because there is no answer", got)
	}
}

// TestPublishInterrupted: Ctrl-C ends a publish that waits for somebody to
// type the message.
func TestPublishInterrupted(t *testing.T) {
	ctx, interrupt := context.WithCancel(context.Background())
	interrupt()
	stdin, keyboard := io.Pipe()
	defer func() { _ = keyboard.Close() }()
	args := []string{"--url=ws://" + nobodyHome(t), "--key=app", "demo", "-"}
	exit := make(chan int, 1)
	go func() { exit <- publishCommand(ctx, args, stdin, io.Discard, io.Discard) }()
	select {
	case got := <-exit:
		if got != 1 {
			t.Errorf("exit %d, want 1", got)
		}
	case <-time.After(diskWait):
		t.Fatal("publish is still reading after Ctrl-C")
	}
}

// TestPublishHalfAMessage: input that breaks off is not published, even if the
// first part of it is JSON by itself.
func TestPublishHalfAMessage(t *testing.T) {
	stdin := io.MultiReader(strings.NewReader("1"), iotest.ErrReader(errors.New("unplugged")))
	args := []string{"--url=ws://" + nobodyHome(t), "--key=app", "demo", "-"}
	var stderr bytes.Buffer
	if exit := publishCommand(context.Background(), args, stdin, io.Discard, &stderr); exit != 1 || !strings.Contains(stderr.String(), "unplugged") {
		t.Errorf("exit %d, stderr %q, want exit 1 and the read error", exit, stderr.String())
	}
}

// TestTailAndPublishUsage covers mistakes in the arguments, which are found
// before anything is sent. A message that is not JSON is one of them.
func TestTailAndPublishUsage(t *testing.T) {
	url := "--url=ws://" + nobodyHome(t)
	check := func(name string, got cmdResult, args []string, want string) {
		t.Helper()
		if got.exit != 1 || got.stdout != "" || !strings.Contains(got.stderr, want) || !strings.Contains(got.stderr, "wirefan "+name+" --help") {
			t.Errorf("wirefan %s %q: %+v, want exit 1 and %q with a pointer to --help on stderr", name, args, got, want)
		}
	}
	for _, tc := range []struct {
		want string
		args []string
	}{
		{"missing CHANNEL", nil},
		{"missing CHANNEL", []string{url, "--key=app"}},
		{"missing --key", []string{url, "demo"}},
		{`unexpected argument "--key=app": flags go before CHANNEL`, []string{url, "demo", "--key=app"}},
		{"control character", []string{url, "--key=app", "de\nmo"}},
		{"128 bytes", []string{url, "--key=app", strings.Repeat("c", 129)}},
		{"--url", []string{"--url=127.0.0.1:8080", "--key=app", "demo"}},
		{"--url", []string{"--url=localhost:8080", "--key=app", "demo"}},
		{"--url", []string{"--url=ws://", "--key=app", "demo"}},
	} {
		check("tail", runTailCommand(tc.args...), tc.args, tc.want)
	}
	for _, tc := range []struct {
		want, stdin string
		args        []string
	}{
		{"missing CHANNEL", "", nil},
		{"missing JSON", "", []string{url, "--key=app", "demo"}},
		{"missing --key", "", []string{url, "demo", "1"}},
		{`unexpected argument "2"`, "", []string{url, "--key=app", "demo", "1", "2"}},
		{`unexpected argument "--key": flags go before CHANNEL`, "", []string{url, "demo", "--key", "app", "1"}},
		{`unexpected argument "1"`, "", []string{url, "--key=app", "demo", "-", "1"}},
		{"not JSON: invalid character 'h'", "", []string{url, "--key=app", "demo", "hello"}},
		{"not JSON: invalid character '{' after top-level value", "", []string{url, "--key=app", "demo", `{"n":1}{"n":2}`}},
		{"not JSON: unexpected end", "", []string{url, "--key=app", "demo", "-"}},
		{"not JSON: invalid character 'x'", "x", []string{url, "--key=app", "demo", "-"}},
	} {
		check("publish", runPublishCommand(tc.stdin, tc.args...), tc.args, tc.want)
	}
	if got := runTailCommand("--help"); got != (cmdResult{stdout: tailHelp}) {
		t.Errorf("wirefan tail --help: %+v, want exit 0 and the help on stdout", got)
	}
	if got := runPublishCommand("", "-h"); got != (cmdResult{stdout: publishHelp}) {
		t.Errorf("wirefan publish -h: %+v, want exit 0 and the help on stdout", got)
	}
}

// TestTailAndPublishURL covers the ways to write --url. A server can be behind
// a proxy that gives it only a part of its paths.
func TestTailAndPublishURL(t *testing.T) {
	for address, want := range map[string]string{
		"ws://127.0.0.1:8080":          "http://127.0.0.1:8080/v1/connect",
		"http://localhost:8080/":       "http://localhost:8080/v1/connect",
		"wss://wirefan.example.com":    "https://wirefan.example.com/v1/connect",
		"https://example.com/wirefan/": "https://example.com/wirefan/v1/connect",
	} {
		u, err := serverURL(address)
		if err != nil {
			t.Errorf("--url=%s: %v", address, err)
			continue
		}
		if got := u.JoinPath("v1/connect").String(); got != want {
			t.Errorf("--url=%s connects to %s, want %s", address, got, want)
		}
	}
	c, _, err := newChannelClient([]string{"--key=app", "demo"}, "CHANNEL")
	if err != nil || c.server.String() != "http://127.0.0.1:8080" {
		t.Errorf("without --url: %+v (%v), want the address the server listens on by default", c, err)
	}
}

// startTailProgram starts the program itself as `wirefan tail` with args and
// returns once it is subscribed.
func startTailProgram(t *testing.T, stdout io.Writer, args ...string) (tail *exec.Cmd, stderr lines) {
	t.Helper()
	tail, stderr = program(t, append([]string{"tail"}, args...)...), make(lines, 10)
	tail.Stdout, tail.Stderr = stdout, stderr
	if err := tail.Start(); err != nil {
		t.Fatal(err)
	}
	if line := stderr.next(t); !strings.HasPrefix(line, "subscribed to ") {
		t.Fatalf("wirefan tail %q said %q, want it to be subscribed", args, line)
	}
	return tail, stderr
}

// TestTailClosedPipe: when nobody reads its output any more, as with
// `| head -1` after the first event, the program says so and exits with 1.
func TestTailClosedPipe(t *testing.T) {
	public, admin := startServer(t)
	id, _ := newKey(t, admin)
	args := []string{"--url=ws://" + public, "--key=" + id, "demo"}
	tail, stderr := startTailProgram(t, unreadPipe(t), args...)
	if got := runPublishCommand("", append(args, "1")...); got.exit != 0 {
		t.Fatalf("publish: %+v", got)
	}
	_ = tail.Wait() // its error only repeats the exit status
	close(stderr)   // so that the read below ends even if tail said nothing
	if exit, said := tail.ProcessState.ExitCode(), <-stderr; exit != 1 || !strings.Contains(said, "wirefan tail: write ") {
		t.Errorf("exit %d, stderr %q, want exit 1 and the error", exit, said)
	}
}

// TestTailSignals: Ctrl-C, or a kill, ends the program with exit status 0.
func TestTailSignals(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Go cannot send these signals on Windows")
	}
	public, admin := startServer(t)
	id, _ := newKey(t, admin)
	for _, sig := range []os.Signal{syscall.SIGINT, syscall.SIGTERM} {
		tail, _ := startTailProgram(t, nil, "--url=ws://"+public, "--key="+id, "demo")
		if err := tail.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
		if err := tail.Wait(); err != nil {
			t.Errorf("wirefan tail after %v: %v, want exit status 0", sig, err)
		}
	}
}

// TestTailAndPublishFromMain runs the program itself.
func TestTailAndPublishFromMain(t *testing.T) {
	public, admin := startServer(t)
	id, _ := newKey(t, admin)
	if got := runProgram(t, "publish", "--url=ws://"+public, "--key="+id, "demo", `{"from":"main"}`); got.exit != 0 || !strings.Contains(got.stdout, `"data":{"from":"main"}`) {
		t.Errorf("wirefan publish: %+v, want exit 0 and the event", got)
	}
	unread := program(t, "publish", "--url=ws://"+public, "--key="+id, "demo", "1")
	unread.Stdout = unreadPipe(t)
	if got := finished(t, unread); got.exit != 1 || !strings.Contains(got.stderr, "wirefan publish: write ") {
		t.Errorf("wirefan publish into a closed pipe: %+v, want exit 1 and the error", got)
	}
	piped := program(t, "publish", "--url=ws://"+public, "--key="+id, "demo", "-")
	piped.Stdin = strings.NewReader(`{"from":"stdin"}`)
	if got := finished(t, piped); got.exit != 0 || !strings.Contains(got.stdout, `"data":{"from":"stdin"}`) {
		t.Errorf("wirefan publish of standard input: %+v, want exit 0 and the event", got)
	}
	if got := runProgram(t, "tail", "--url=ws://"+public, "--key=no-such-key", "demo"); got.exit != 1 || !strings.Contains(got.stderr, "invalid key") {
		t.Errorf("wirefan tail with an unknown key: %+v, want exit 1", got)
	}
	if got := runProgram(t, "--help"); !strings.Contains(got.stderr, "wirefan tail") || !strings.Contains(got.stderr, "wirefan publish") {
		t.Errorf("wirefan --help: %+v, want it to name both commands", got)
	}
}
