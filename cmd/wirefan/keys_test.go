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
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// startServer runs a server with the given flags inside the test until the test
// ends, and returns the addresses of its public and its admin listener. Its keys
// are in memory, and its state directory is where the commands look without
// --state-dir.
func startServer(t *testing.T, flags ...string) (public, admin string) {
	t.Helper()
	t.Setenv("WIREFAN_STATE_DIR", t.TempDir())
	public, admin = freeAddr(t), freeAddr(t)
	cfg, err := parseFlags(append([]string{
		"--allowed-origins=https://example.com", "--store=memory", "--listen=" + public, "--admin-addr=" + admin,
	}, flags...))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("server: %v", err)
			}
		case <-time.After(diskWait):
			t.Error("server did not shut down")
		}
	})
	waitHealthy(t, public)
	// The admin listener starts by itself, so it can be later than the other.
	for deadline := time.Now().Add(diskWait); ; time.Sleep(25 * time.Millisecond) {
		c, err := net.Dial("tcp", admin)
		if err == nil {
			_ = c.Close()
			return public, admin
		}
		if time.Now().After(deadline) {
			t.Fatalf("admin listener: %v", err)
		}
	}
}

// nobodyHome is the address of a server that fails the test when a request
// arrives.
func nobodyHome(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("a request was sent: %s %s", r.Method, r.URL)
	}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

// runKeysCommand runs `wirefan keys` with args inside the test.
func runKeysCommand(args ...string) cmdResult {
	var stdout, stderr bytes.Buffer
	exit := keysCommand(context.Background(), args, &stdout, &stderr)
	return cmdResult{exit, stdout.String(), stderr.String()}
}

// connect opens a WebSocket with a key and reads the `connected` frame.
func connect(ctx context.Context, public, id string) (*websocket.Conn, error) {
	ws, _, err := websocket.Dial(ctx, "ws://"+public+"/v1/connect?key="+id, nil)
	if err != nil {
		return nil, err
	}
	if _, _, err := ws.Read(ctx); err != nil {
		_ = ws.CloseNow()
		return nil, err
	}
	return ws, nil
}

// TestKeysCommand makes two keys on a running server, uses one, lists both and
// revokes the first. Nobody tells the command the admin token: it has to find
// the one the server wrote.
func TestKeysCommand(t *testing.T) {
	t.Setenv("WIREFAN_ADMIN_TOKEN", "")
	public, admin := startServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), diskWait)
	defer cancel()

	got := runKeysCommand("create", "--admin-addr", admin, "--name", "first app")
	first := regexp.MustCompile(`^id      ([0-9A-Z]{26})\nsecret  ([0-9a-f]{64})\n$`).FindStringSubmatch(got.stdout)
	if got.exit != 0 || first == nil || !strings.Contains(got.stderr, "only this once") {
		t.Fatalf("create: %+v, want exit 0, an id and a secret, and a warning on stderr", got)
	}
	id, secret := first[1], first[2]
	// The list is sorted by id, and ids made in the same millisecond are in no
	// order.
	for now := time.Now().UnixMilli(); time.Now().UnixMilli() == now; {
		time.Sleep(time.Millisecond)
	}
	got = runKeysCommand("create", "--admin-addr", admin, "--name", "second", "--json")
	var second struct{ ID, Name, Secret string }
	if err := json.Unmarshal([]byte(got.stdout), &second); err != nil || got.exit != 0 || second.ID == "" || second.Name != "second" || second.Secret == "" {
		t.Fatalf("create --json: %+v (%v), want exit 0 and the server's JSON", got, err)
	}

	// The id is all a client needs to connect, and the secret signs tokens.
	ws, err := connect(ctx, public, id)
	if err != nil {
		t.Fatalf("connect with the new key: %v", err)
	}
	defer func() { _ = ws.CloseNow() }()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+public+"/v1/auth/sign",
		strings.NewReader(`{"socket_id":"01HKQ8M5YVF3T6X9N2Q1ZRWBP4","channel":"private-room"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+id+":"+secret)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("sign with the new secret: status %d, want 200", res.StatusCode)
	}

	const stamp = `\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ`
	table := func(firstRevoked string) *regexp.Regexp {
		return regexp.MustCompile(`^ID +NAME +CREATED +REVOKED\n` +
			id + `  first app  ` + stamp + `  ` + firstRevoked + `\n` +
			second.ID + `  second     ` + stamp + `  -\n$`)
	}
	if got := runKeysCommand("list", "--admin-addr", admin); got.exit != 0 || got.stderr != "" || !table("-").MatchString(got.stdout) {
		t.Errorf("list: %+v, want exit 0 and both keys, in the order they were made", got)
	}
	for _, args := range [][]string{{"list"}, {"list", "--json"}} {
		got := runKeysCommand(append(args, "--admin-addr", admin)...)
		if !strings.Contains(got.stdout, id) || strings.Contains(got.stdout, secret) || strings.Contains(got.stdout, second.Secret) {
			t.Errorf("%q: %+v, want the ids and no secret", args, got)
		}
	}

	if got := runKeysCommand("revoke", "--admin-addr", admin, id); got != (cmdResult{stdout: "revoked\n"}) {
		t.Errorf("revoke: %+v, want exit 0 and \"revoked\"", got)
	}
	var closed websocket.CloseError
	if _, _, err := ws.Read(ctx); !errors.As(err, &closed) || closed.Code != websocket.StatusPolicyViolation || closed.Reason != "key revoked" {
		t.Errorf("open connection of the revoked key: %v, want it closed with 1008 key revoked", err)
	}
	if got := runKeysCommand("list", "--admin-addr", admin); !table(stamp).MatchString(got.stdout) {
		t.Errorf("list after revoke: %+v, want a time under REVOKED for the first key only", got)
	}
}

// brokenPipe is an output that takes nothing.
type brokenPipe struct{}

func (brokenPipe) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// TestKeysCreateCannotPrint proves that a key whose secret got lost on the way
// out is not a silent success. Nobody can use that key, but it works, so the
// error has to name it for the operator to revoke.
func TestKeysCreateCannotPrint(t *testing.T) {
	t.Setenv("WIREFAN_ADMIN_TOKEN", "")
	_, admin := startServer(t)
	for _, args := range [][]string{{"create"}, {"create", "--json"}} {
		var stderr bytes.Buffer
		exit := keysCommand(context.Background(), append(args, "--admin-addr", admin, "--name", "lost"), brokenPipe{}, &stderr)
		id := regexp.MustCompile(`[0-9A-Z]{26}`).FindString(stderr.String())
		if list := runKeysCommand("list", "--admin-addr", admin); exit != 1 || id == "" || !strings.Contains(list.stdout, id) {
			t.Errorf("%q without a working stdout: exit %d, stderr %q, want exit 1 and the id of the new key", args, exit, stderr.String())
		}
	}
}

// TestKeysRefused covers what a running server says no to. A server that takes
// its token from WIREFAN_ADMIN_TOKEN can leave an old admin.token behind, which
// the command finds when the variable is not set for it too, so a refused
// token has to be reported with the place it came from. The token itself is
// not shown.
func TestKeysRefused(t *testing.T) {
	t.Setenv("WIREFAN_ADMIN_TOKEN", "right-token")
	_, admin := startServer(t)

	got := runKeysCommand("revoke", "--admin-addr", admin, "no/such key")
	if got.exit != 1 || got.stdout != "" || !strings.Contains(got.stderr, "/v1/keys/no%2Fsuch%20key: 404 Not Found: not found") {
		t.Errorf("revoke with an unknown id: %+v, want exit 1 and the server's answer", got)
	}

	t.Setenv("WIREFAN_ADMIN_TOKEN", "wrong-token")
	got = runKeysCommand("list", "--admin-addr", admin)
	if got.exit != 1 || got.stdout != "" || !strings.Contains(got.stderr, "401 Unauthorized") || !strings.Contains(got.stderr, "from $WIREFAN_ADMIN_TOKEN") {
		t.Errorf("wrong token in the environment: %+v, want exit 1 and a 401 that names the variable", got)
	}

	t.Setenv("WIREFAN_ADMIN_TOKEN", "")
	stale := t.TempDir()
	file := filepath.Join(stale, "admin.token")
	if err := os.WriteFile(file, []byte("wrong-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stderr := got.stderr
	got = runKeysCommand("list", "--admin-addr", admin, "--state-dir", stale)
	if got.exit != 1 || got.stdout != "" || !strings.Contains(got.stderr, "401 Unauthorized") || !strings.Contains(got.stderr, "from "+file) {
		t.Errorf("wrong token in a file: %+v, want exit 1 and a 401 that names the file", got)
	}
	if strings.Contains(stderr+got.stderr, "wrong-token") {
		t.Errorf("the token is in the error: %s%s", stderr, got.stderr)
	}
}

// TestKeysMissingToken proves that a missing admin token is an error naming
// the file looked at, and that looking creates nothing. The server would
// create the directory and write a new token.
func TestKeysMissingToken(t *testing.T) {
	t.Setenv("WIREFAN_ADMIN_TOKEN", "")
	addr := nobodyHome(t)
	dir := t.TempDir()
	t.Chdir(dir)
	for _, tc := range []struct{ env, flag, want string }{
		{"", "", "var"},
		{"from-env", "", "from-env"},
		{"from-env", "from-flag", "from-flag"},
	} {
		t.Setenv("WIREFAN_STATE_DIR", tc.env)
		args := []string{"create", "--admin-addr", addr, "--name", "app"}
		if tc.flag != "" {
			args = append(args, "--state-dir", tc.flag)
		}
		want, err := filepath.Abs(filepath.Join(tc.want, "admin.token"))
		if err != nil {
			t.Fatal(err)
		}
		if got := runKeysCommand(args...); got.exit != 1 || got.stdout != "" || !strings.Contains(got.stderr, want) || !strings.Contains(got.stderr, "--state-dir") {
			t.Errorf("WIREFAN_STATE_DIR=%s wirefan keys %q: %+v, want exit 1 and an error naming %s", tc.env, args, got, want)
		}
		if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
			t.Fatalf("wirefan keys %q left %v (%v)", args, left, err)
		}
	}

	// The server counts a file without a token as missing too.
	if err := os.WriteFile("admin.token", []byte("\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := runKeysCommand("list", "--admin-addr", addr, "--state-dir", dir); got.exit != 1 || !strings.Contains(got.stderr, "no admin token") {
		t.Errorf("an empty admin.token: %+v, want exit 1", got)
	}
}

// TestKeysUsage covers mistakes in the arguments. Each is an error that names
// the mistake before anything is sent, and only a request for help is a
// success.
func TestKeysUsage(t *testing.T) {
	t.Setenv("WIREFAN_ADMIN_TOKEN", "token")
	addr := nobodyHome(t)
	for _, tc := range []struct{ args, want string }{
		{"", "missing command"},
		{"rotate", `unknown command "rotate"`},
		{"create --admin-addr=ADDR", "missing --name"},
		{"create --admin-addr=ADDR --name=", "missing --name"},
		{"create --admin-addr=ADDR --name=my app", `unexpected argument "app"`},
		{"create --admin-addr=ADDR app", `unexpected argument "app"`},
		{"list --admin-addr=ADDR app", `unexpected argument "app"`},
		{"list --admin-addr=127.0.0.1", "--admin-addr"},
		{"list --admin-addr=http://ADDR", "--admin-addr"},
		{"revoke --admin-addr=ADDR", "missing ID"},
		{"revoke --admin-addr=ADDR one two", `unexpected argument "two"`},
		{"revoke one --admin-addr=ADDR", `unexpected argument "--admin-addr=` + addr + `": flags go before ID`},
		{"revoke --admin-addr=ADDR --json one", "-json"},
	} {
		args := strings.Fields(strings.ReplaceAll(tc.args, "ADDR", addr))
		if got := runKeysCommand(args...); got.exit != 1 || got.stdout != "" || !strings.Contains(got.stderr, tc.want) || !strings.Contains(got.stderr, "wirefan keys --help") {
			t.Errorf("wirefan keys %q: %+v, want exit 1 and %q with a pointer to --help on stderr", args, got, tc.want)
		}
	}
	if got := runKeysCommand("revoke", "--admin-addr", addr, ""); got.exit != 1 || !strings.Contains(got.stderr, "missing ID") {
		t.Errorf("revoke with an empty id: %+v, want exit 1", got)
	}
	for _, args := range []string{"--help", "-h", "help", "create --help", "list -h", "revoke --help"} {
		if got := runKeysCommand(strings.Fields(args)...); got.exit != 0 || got.stdout != keysHelp || got.stderr != "" {
			t.Errorf("wirefan keys %s: %+v, want exit 0 and the help on stdout", args, got)
		}
	}
}

// TestKeysAddressWithInterface: --admin-addr of the server can name an interface,
// such as [fe80::1%wg0]:6060, and the commands have to take the same address. The
// context is over before the request can leave, so nothing is sent.
func TestKeysAddressWithInterface(t *testing.T) {
	t.Setenv("WIREFAN_ADMIN_TOKEN", "token")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stderr bytes.Buffer
	exit := keysCommand(ctx, []string{"list", "--admin-addr", "[fe80::1%wg0]:6060"}, io.Discard, &stderr)
	if exit != 1 || !strings.Contains(stderr.String(), `"http://[fe80::1%25wg0]:6060/v1/keys": context canceled`) {
		t.Errorf("list: exit %d, stderr %q, want the address accepted and the request canceled", exit, stderr.String())
	}
}

// TestKeysAnswers gives the command answers a test server cannot be made to
// give: keys out of order, names that would break the table or reach the
// terminal as an escape sequence, and answers that are not the admin API's.
func TestKeysAnswers(t *testing.T) {
	t.Setenv("WIREFAN_ADMIN_TOKEN", "token")
	status, body := http.StatusOK, `[ {"id":"3","name":"a\tb\nc","created_at":"2026-11-20T10:02:13.5Z"},
  {"id":"1","name":"app","created_at":"2026-11-20T10:02:11.123Z","revoked_at":"2026-11-21T00:30:00+01:00"},
  {"id":"2","name":"\u001b[31mred","created_at":"2026-11-20T10:02:12Z"} ]`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	addr := srv.Listener.Addr().String()

	want := strings.Join([]string{
		`ID  NAME           CREATED               REVOKED`,
		`1   app            2026-11-20T10:02:11Z  2026-11-20T23:30:00Z`,
		`2   "\x1b[31mred"  2026-11-20T10:02:12Z  -`,
		`3   "a\tb\nc"      2026-11-20T10:02:13Z  -`,
		``}, "\n")
	if got := runKeysCommand("list", "--admin-addr", addr); got != (cmdResult{stdout: want}) {
		t.Errorf("list: exit %d, stderr %q, stdout:\n%s\nwant:\n%s", got.exit, got.stderr, got.stdout, want)
	}
	if got := runKeysCommand("list", "--json", "--admin-addr", addr); got != (cmdResult{stdout: body}) {
		t.Errorf("list --json: %+v, want the answer unchanged", got)
	}

	for _, tc := range []struct {
		status     int
		body, want string
	}{
		{http.StatusInternalServerError, "internal error\n", "/v1/keys: 500 Internal Server Error: internal error\n"},
		{http.StatusOK, "<!doctype html>", "invalid character '<'"},
	} {
		status, body = tc.status, tc.body
		if got := runKeysCommand("list", "--admin-addr", addr); got.exit != 1 || got.stdout != "" || !strings.Contains(got.stderr, tc.want) {
			t.Errorf("list answered with %d %q: %+v, want exit 1 and %q", tc.status, tc.body, got, tc.want)
		}
	}
}

// TestKeysNoAnswer: a server that accepts the connection and never answers is
// an error once replyWait is over.
func TestKeysNoAnswer(t *testing.T) {
	t.Setenv("WIREFAN_ADMIN_TOKEN", "token")
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()
	defer func(d time.Duration) { replyWait = d }(replyWait)
	replyWait = 100 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), diskWait)
	defer cancel()
	var stderr bytes.Buffer
	exit := keysCommand(ctx, []string{"list", "--admin-addr", silent.Addr().String()}, io.Discard, &stderr)
	if exit != 1 || ctx.Err() != nil {
		t.Errorf("list: exit %d (%v), stderr %q, want it to give up by itself with exit 1", exit, ctx.Err(), stderr.String())
	}
}

// TestKeysFromMain runs the program itself. It also proves that the admin token
// never goes to a proxy. Go skips the proxy for a loopback address anyway, so
// this uses 0.0.0.0, which reaches the same listener but is not one.
func TestKeysFromMain(t *testing.T) {
	t.Setenv("WIREFAN_ADMIN_TOKEN", "")
	_, admin := startServer(t)
	_, port, err := net.SplitHostPort(admin)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HTTP_PROXY", "http://"+nobodyHome(t))
	if got := runProgram(t, "keys", "create", "--admin-addr=0.0.0.0:"+port, "--name=app"); got.exit != 0 || !strings.Contains(got.stdout, "\nsecret  ") {
		t.Errorf("wirefan keys create: %+v, want exit 0 and a secret", got)
	}
	// Nobody reads the secret, as with `| jq` when there is no jq. The program has
	// to live long enough to say which key to revoke.
	lost := program(t, "keys", "create", "--admin-addr=0.0.0.0:"+port, "--name=lost")
	lost.Stdout = unreadPipe(t)
	if got := finished(t, lost); got.exit != 1 || !strings.Contains(got.stderr, "so revoke it: write ") {
		t.Errorf("wirefan keys create into a closed pipe: %+v, want exit 1 and the key to revoke", got)
	}
	if got := runProgram(t, "keys", "revoke"); got.exit != 1 || !strings.Contains(got.stderr, "missing ID") {
		t.Errorf("wirefan keys revoke: %+v, want exit 1", got)
	}
	if got := runProgram(t, "--help"); !strings.Contains(got.stderr, "wirefan keys") {
		t.Errorf("wirefan --help: %+v, want it to name the command", got)
	}
}
