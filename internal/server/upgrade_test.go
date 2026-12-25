package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/EthanY33/wirefan/internal/auth"
	"github.com/EthanY33/wirefan/internal/conn"
	"github.com/EthanY33/wirefan/internal/fanout"
	"github.com/EthanY33/wirefan/internal/hub"
	"github.com/EthanY33/wirefan/internal/ratelimit"
	"github.com/EthanY33/wirefan/internal/registry"
	"github.com/EthanY33/wirefan/internal/store"
	"github.com/coder/websocket"
)

func TestUpgradeRequiresKey(t *testing.T) {
	h := newTestUpgrader(t)
	srv := httptest.NewServer(h)
	defer srv.Close()
	res, err := http.Get(srv.URL + "/v1/connect")
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", res.StatusCode)
	}
}

func TestUpgradeSucceeds(t *testing.T) {
	s := store.NewMemory()
	secret, _ := auth.GenerateSecret()
	k, _ := s.CreateKey(context.Background(), "t", auth.HashSecret(secret))
	rl := ratelimit.New(100, 200, time.Hour)
	t.Cleanup(rl.Close)
	h := NewUpgradeHandler(UpgradeDeps{
		Store:          s,
		AllowedOrigins: []string{"*"},
		Registry:       registry.NewSyncMap(),
		SigningSecret:  "test-signing-secret",
		Fanout:         fanout.NewPerConn(),
		RateLimit:      rl,
		Policy:         conn.PolicyDisconnect{},
		Hub:            hub.New(),
	})
	srv := httptest.NewServer(h)
	defer srv.Close()
	wsURL := strings.Replace(srv.URL, "http", "ws", 1) + "/v1/connect?key=" + k.ID
	c, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	_ = c.Close(websocket.StatusNormalClosure, "")
}

func newTestUpgrader(t *testing.T) http.Handler {
	rl := ratelimit.New(100, 200, time.Hour)
	t.Cleanup(rl.Close)
	return NewUpgradeHandler(UpgradeDeps{
		Store:          store.NewMemory(),
		AllowedOrigins: []string{"*"},
		Registry:       registry.NewSyncMap(),
		SigningSecret:  "test-signing-secret",
		Fanout:         fanout.NewPerConn(),
		RateLimit:      rl,
		Policy:         conn.PolicyDisconnect{},
		Hub:            hub.New(),
	})
}

func TestParseTrustedProxies(t *testing.T) {
	tests := []struct {
		in   string
		want int
	}{
		{"", 0},
		{"127.0.0.1", 1},
		{"127.0.0.1/32", 1},
		{"10.0.0.0/8,192.168.0.0/16", 2},
		{"127.0.0.1, ::1", 2},
		{"  not-a-cidr  ", 0},
		{"10.0.0.0/8,bogus,192.168.0.0/16", 2}, // bad entry dropped
	}
	for _, tt := range tests {
		got := parseTrustedProxies(tt.in)
		if len(got) != tt.want {
			t.Errorf("parseTrustedProxies(%q) = %d prefixes, want %d", tt.in, len(got), tt.want)
		}
	}
}

// TestTrustedProxiesWarnsOnBadEntry: an entry that is neither a CIDR nor an
// IP address used to vanish without a word, and behind the proxy it was meant
// to name, the per-IP cap then counted every client as one, as would the limit
// WIREFAN_KEY_IP_RATE sets. Building the server must name each such entry in
// one warning, keep the good entries next to it, and stay quiet about a list
// that is fine.
func TestTrustedProxiesWarnsOnBadEntry(t *testing.T) {
	cases := []struct {
		name, env string
		trusted   int
		warned    []string // the entry as each warning shows it, in order
	}{
		{"unset", "", 0, nil},
		{"valid list", "127.0.0.1, 10.0.0.0/8,2001:db8::/32,::1", 4, nil},
		{"trailing comma", "127.0.0.1,", 1, nil},
		{"typo between good entries", "10.0.0.0/8,172.17.0.0/33,::1", 2, []string{`entry=172.17.0.0/33`}},
		// docker run --env-file keeps the quotes as part of the value.
		{"quoted CIDR", `"172.17.0.0/16"`, 0, []string{`entry="\"172.17.0.0/16\""`}},
		{"quoted list", `"10.0.0.0/8,192.168.0.0/16"`, 0, []string{`entry="\"10.0.0.0/8"`, `entry="192.168.0.0/16\""`}},
		{"line break", "bogus\nlevel=ERROR msg=forged", 0, []string{`entry="bogus?level=ERROR msg=forged"`}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("WIREFAN_IP_CAP", "")
			t.Setenv("WIREFAN_TRUSTED_PROXIES", c.env)
			logs := captureLogs(t)
			h := NewUpgradeHandler(UpgradeDeps{})

			if len(h.trustedProxies) != c.trusted {
				t.Errorf("%d trusted prefixes, want %d", len(h.trustedProxies), c.trusted)
			}
			var lines []string
			if out := strings.TrimSpace(logs.String()); out != "" {
				lines = strings.Split(out, "\n")
			}
			if len(lines) != len(c.warned) {
				t.Fatalf("%d log lines, want %d; log output: %q", len(lines), len(c.warned), lines)
			}
			for i, entry := range c.warned {
				for _, want := range []string{"level=WARN", "WIREFAN_TRUSTED_PROXIES", entry, "per-IP cap", "WIREFAN_KEY_IP_RATE"} {
					if !strings.Contains(lines[i], want) {
						t.Errorf("warning %d does not contain %s: %s", i, want, lines[i])
					}
				}
			}
		})
	}
}

func TestClientIPNoTrust(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "203.0.113.5:1234"
	r.Header.Set("X-Forwarded-For", "8.8.8.8")
	if got := clientIP(r, nil); got != "203.0.113.5" {
		t.Errorf("untrusted: got %q, want %q (XFF must be ignored without trust)", got, "203.0.113.5")
	}
}

func TestClientIPTrustedProxyPicksRightmostUntrusted(t *testing.T) {
	trusted := parseTrustedProxies("127.0.0.1/32,10.0.0.0/8")
	cases := []struct {
		name       string
		remoteAddr string
		xff        string
		want       string
	}{
		{
			"loopback proxy + single client",
			"127.0.0.1:8000", "203.0.113.5", "203.0.113.5",
		},
		{
			"chain of trusted proxies — first untrusted is the client",
			"127.0.0.1:8000", "203.0.113.5, 10.0.0.5, 127.0.0.1", "203.0.113.5",
		},
		{
			"client tries to forge — first untrusted hop wins",
			"127.0.0.1:8000", "1.2.3.4, 9.9.9.9, 10.0.0.5", "9.9.9.9",
		},
		{
			"all hops trusted — fall back to leftmost",
			"127.0.0.1:8000", "10.0.0.1, 127.0.0.1, 10.0.0.2", "10.0.0.1",
		},
		{
			"untrusted source ignores XFF",
			"203.0.113.5:1234", "1.2.3.4", "203.0.113.5",
		},
		{
			"IPv6 loopback proxy",
			"[::1]:8000", "203.0.113.5", "203.0.113.5",
		},
	}
	// Add ::1 to trusted for the IPv6 case.
	trusted = append(trusted, mustPrefix(t, "::1/128"))
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr = c.remoteAddr
			if c.xff != "" {
				r.Header.Set("X-Forwarded-For", c.xff)
			}
			got := clientIP(r, trusted)
			if got != c.want {
				t.Errorf("clientIP = %q, want %q", got, c.want)
			}
		})
	}
}

// TestClientIPReadsEveryForwardedForLine: X-Forwarded-For may arrive as
// several header lines, which mean the same as one comma-joined line in
// that order. A proxy that adds its hop as a new line (HAProxy's
// "option forwardfor") leaves a client-sent line first, and reading only
// that first line let the client name its own per-IP cap bucket.
func TestClientIPReadsEveryForwardedForLine(t *testing.T) {
	trusted := parseTrustedProxies("127.0.0.1/32,10.0.0.0/8")
	cases := []struct {
		name  string
		lines []string
		want  string
	}{
		{
			"proxy appends its line after a client-sent one",
			[]string{"198.51.100.77", "203.0.113.5"}, "203.0.113.5",
		},
		{
			"the same list folded into one line",
			[]string{"198.51.100.77, 203.0.113.5"}, "203.0.113.5",
		},
		{
			"client sends several lines, proxy appends the real hop",
			[]string{"1.2.3.4", "9.9.9.9, 10.0.0.5", "203.0.113.5"}, "203.0.113.5",
		},
		{
			"trusted hops on later lines are skipped",
			[]string{"1.2.3.4", "203.0.113.5", "10.0.0.5, 127.0.0.1"}, "203.0.113.5",
		},
		{
			"every hop on every line trusted, fall back to leftmost",
			[]string{"10.0.0.1", "127.0.0.1"}, "10.0.0.1",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr = "127.0.0.1:8000"
			for _, line := range c.lines {
				r.Header.Add("X-Forwarded-For", line)
			}
			if got := clientIP(r, trusted); got != c.want {
				t.Errorf("clientIP = %q, want %q", got, c.want)
			}
		})
	}
}

// TestIPCapCountsClientBehindLineAppendingProxy is the end-to-end half: with
// a cap of one, a client behind a trusted proxy that appends its own
// X-Forwarded-For line must be refused its second socket however it varies
// the line it sends itself.
func TestIPCapCountsClientBehindLineAppendingProxy(t *testing.T) {
	t.Setenv("WIREFAN_IP_CAP", "1")
	t.Setenv("WIREFAN_TRUSTED_PROXIES", "127.0.0.1/32,::1/128")
	ctx := context.Background()
	s := store.NewMemory()
	secret, _ := auth.GenerateSecret()
	k, _ := s.CreateKey(ctx, "t", auth.HashSecret(secret))
	rl := ratelimit.New(100, 200, time.Hour)
	t.Cleanup(rl.Close)
	h := NewUpgradeHandler(UpgradeDeps{
		Store:          s,
		AllowedOrigins: []string{"*"},
		Registry:       registry.NewSyncMap(),
		SigningSecret:  "test-signing-secret",
		Fanout:         fanout.NewPerConn(),
		RateLimit:      rl,
		Policy:         conn.PolicyDisconnect{},
		Hub:            hub.New(),
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close) // runs after the per-socket cleanups below
	wsURL := strings.Replace(srv.URL, "http", "ws", 1) + "/v1/connect?key=" + k.ID

	// dial sends the client's own X-Forwarded-For line first and the line
	// the proxy appended, carrying the client's real address, second.
	// Accepted sockets stay open until the test ends so they hold the cap.
	dial := func(clientSent, proxyAppended string) (accepted bool, status int) {
		t.Helper()
		hdr := http.Header{}
		hdr.Add("X-Forwarded-For", clientSent)
		hdr.Add("X-Forwarded-For", proxyAppended)
		c, res, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
		if res != nil {
			status = res.StatusCode
		}
		if err != nil {
			return false, status
		}
		t.Cleanup(func() { _ = c.Close(websocket.StatusNormalClosure, "") })
		return true, status
	}

	if ok, status := dial("198.51.100.1", "203.0.113.5"); !ok {
		t.Fatalf("first socket refused (status %d), want accepted", status)
	}
	ok, status := dial("198.51.100.2", "203.0.113.5")
	if ok {
		t.Fatal("second socket from the same client accepted: the address it sent itself chose its cap bucket")
	}
	if status != http.StatusTooManyRequests {
		t.Fatalf("second socket from the same client got status %d, want %d", status, http.StatusTooManyRequests)
	}
	if ok, status := dial("198.51.100.2", "203.0.113.6"); !ok {
		t.Fatalf("socket from a different client refused (status %d), want accepted", status)
	}
}

func TestParseIPCap(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{"", defaultIPCap},
		{"500", 500},
		{" 1000 ", 1000},
		{"0", defaultIPCap},
		{"-5", defaultIPCap},
		{"lots", defaultIPCap},
	}
	for _, c := range cases {
		if got := parseIPCap(c.raw); got != c.want {
			t.Errorf("parseIPCap(%q) = %d, want %d", c.raw, got, c.want)
		}
	}
}

func TestNewUpgradeHandlerHonorsIPCapEnv(t *testing.T) {
	t.Setenv("WIREFAN_IP_CAP", "12345")
	h := NewUpgradeHandler(UpgradeDeps{})
	if h.ipCap != 12345 {
		t.Fatalf("ipCap = %d, want 12345", h.ipCap)
	}
}

// TestIPCapKeysIPv6By64 proves the per-IP connection cap counts an IPv6
// client by its /64 while IPv4 stays keyed by the full address. One
// subscriber line is routinely delegated a whole /64 and can source
// connections from any address in it, so keying on the full IPv6 address
// let a single client rotate addresses and never hit the cap. Addresses
// reach the handler through X-Forwarded-For from a trusted loopback proxy,
// the same path production uses behind a reverse proxy.
func TestIPCapKeysIPv6By64(t *testing.T) {
	t.Setenv("WIREFAN_IP_CAP", "1")
	t.Setenv("WIREFAN_TRUSTED_PROXIES", "127.0.0.1/32,::1/128")
	ctx := context.Background()
	s := store.NewMemory()
	secret, _ := auth.GenerateSecret()
	k, _ := s.CreateKey(ctx, "t", auth.HashSecret(secret))
	rl := ratelimit.New(100, 200, time.Hour)
	t.Cleanup(rl.Close)
	h := NewUpgradeHandler(UpgradeDeps{
		Store:          s,
		AllowedOrigins: []string{"*"},
		Registry:       registry.NewSyncMap(),
		SigningSecret:  "test-signing-secret",
		Fanout:         fanout.NewPerConn(),
		RateLimit:      rl,
		Policy:         conn.PolicyDisconnect{},
		Hub:            hub.New(),
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close) // runs after the per-socket cleanups below
	wsURL := strings.Replace(srv.URL, "http", "ws", 1) + "/v1/connect?key=" + k.ID

	// dialFrom opens a socket that claims to come from client. Accepted
	// sockets stay open until the test ends so they keep holding the cap.
	dialFrom := func(client string) (accepted bool, status int) {
		t.Helper()
		hdr := http.Header{}
		hdr.Set("X-Forwarded-For", client)
		c, res, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
		if res != nil {
			status = res.StatusCode
		}
		if err != nil {
			return false, status
		}
		t.Cleanup(func() { _ = c.Close(websocket.StatusNormalClosure, "") })
		return true, status
	}
	mustAccept := func(client, why string) {
		t.Helper()
		if ok, status := dialFrom(client); !ok {
			t.Fatalf("%s: dial from %s refused (status %d), want accepted", why, client, status)
		}
	}
	mustCap := func(client, why string) {
		t.Helper()
		ok, status := dialFrom(client)
		if ok {
			t.Fatalf("%s: dial from %s accepted, want the per-IP cap to refuse it", why, client)
		}
		if status != http.StatusTooManyRequests {
			t.Fatalf("%s: dial from %s got status %d, want %d", why, client, status, http.StatusTooManyRequests)
		}
	}

	mustAccept("2001:db8:1:2::1", "first IPv6 client")
	mustCap("2001:db8:1:2:ffff:ffff:ffff:9", "another address in the same /64")
	mustAccept("2001:db8:1:3::1", "a different /64 is a different client")

	mustAccept("203.0.113.5", "first IPv4 client")
	mustAccept("203.0.113.6", "an IPv4 neighbor is a different client")
	mustCap("203.0.113.5", "the same IPv4 address again")
	// An IPv4-mapped IPv6 address is that IPv4 client. Taking its /64
	// instead would put every mapped client in the one ::/64 bucket.
	mustCap("::ffff:203.0.113.5", "the IPv4-mapped form of a capped IPv4 address")
}

// TestKeyIPLimitCountsIPv6By64 proves the limit on what one client address may
// use of an API key's budget tells clients apart the way the per-IP connection
// cap does (TestIPCapKeysIPv6By64): an IPv6 client by its /64, an IPv4 client
// by its full address.
func TestKeyIPLimitCountsIPv6By64(t *testing.T) {
	t.Setenv("WIREFAN_TRUSTED_PROXIES", "127.0.0.1/32,::1/128")
	ctx := context.Background()
	s := store.NewMemory()
	secret, _ := auth.GenerateSecret()
	k, _ := s.CreateKey(ctx, "t", auth.HashSecret(secret))
	rl := ratelimit.New(100, 200, time.Hour)
	t.Cleanup(rl.Close)
	// One request for each address, and never another.
	perAddress := ratelimit.New(0, 1, time.Hour)
	t.Cleanup(perAddress.Close)
	srv := httptest.NewServer(NewUpgradeHandler(UpgradeDeps{
		Store:          s,
		AllowedOrigins: []string{"*"},
		Registry:       registry.NewSyncMap(),
		SigningSecret:  "test-signing-secret",
		Fanout:         fanout.NewPerConn(),
		RateLimit:      rl,
		KeyIPLimit:     perAddress,
		Policy:         conn.PolicyDisconnect{},
		Hub:            hub.New(),
	}))
	t.Cleanup(srv.Close)
	wsURL := strings.Replace(srv.URL, "http", "ws", 1) + "/v1/connect?key=" + k.ID

	// subscribeFrom opens a socket that claims to come from client and returns
	// the reply to its first request.
	subscribeFrom := func(client string) string {
		t.Helper()
		hdr := http.Header{}
		hdr.Set("X-Forwarded-For", client)
		c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatalf("dial from %s: %v", client, err)
		}
		defer func() { _ = c.CloseNow() }()
		if _, _, err := c.Read(ctx); err != nil { // connected hello
			t.Fatalf("hello from %s: %v", client, err)
		}
		if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"subscribe","channel":"public-x"}`)); err != nil {
			t.Fatalf("subscribe from %s: %v", client, err)
		}
		_, reply, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("reply to %s: %v", client, err)
		}
		return string(reply)
	}

	const allowed = `"type":"subscribed"`
	const refused = `"message":"too many requests from this address for this API key"`
	for _, tc := range []struct{ client, who, want string }{
		{"2001:db8:1:2::1", "first IPv6 client", allowed},
		{"2001:db8:1:2:ffff:ffff:ffff:9", "another address in the same /64", refused},
		{"2001:db8:1:3::1", "a different /64", allowed},
		{"203.0.113.5", "first IPv4 client", allowed},
		{"203.0.113.6", "an IPv4 neighbor", allowed},
		{"203.0.113.5", "the same IPv4 address again", refused},
		{"::ffff:203.0.113.5", "the IPv4-mapped form of the same address", refused},
	} {
		if got := subscribeFrom(tc.client); !strings.Contains(got, tc.want) {
			t.Errorf("%s (%s): got %s, want %s", tc.who, tc.client, got, tc.want)
		}
	}
}

func TestIPCapKey(t *testing.T) {
	cases := []struct{ in, want string }{
		{"203.0.113.5", "203.0.113.5"},
		{"2001:db8:1:2::1", "2001:db8:1:2::/64"},
		{"2001:db8:1:2:aaaa:bbbb:cccc:dddd", "2001:db8:1:2::/64"},
		{"fe80::1%eth0", "fe80::/64"},
		{"::ffff:203.0.113.5", "203.0.113.5"},
		{"not-an-ip", "not-an-ip"},
	}
	for _, c := range cases {
		if got := ipCapKey(c.in); got != c.want {
			t.Errorf("ipCapKey(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func mustPrefix(t *testing.T, s string) netip.Prefix {
	t.Helper()
	p, err := netip.ParsePrefix(s)
	if err != nil {
		t.Fatalf("ParsePrefix(%q): %v", s, err)
	}
	return p
}

// TestFailedUpgradesCannotFloodLog: the id of a key is public in a web page, and
// whoever has it can make upgrades fail as fast as they like. Each one used to
// write a warning. journald drops what a service logs above a rate, so a flood of
// them cost the audit lines that came in between. A server that keeps refusing
// upgrades still has to say so.
func TestFailedUpgradesCannotFloodLog(t *testing.T) {
	logs := captureLogs(t)
	s := store.NewMemory()
	k, err := s.CreateKey(context.Background(), "t", "no-secret")
	if err != nil {
		t.Fatal(err)
	}
	// The clock in here is fake and stands still while the requests are served.
	synctest.Test(t, func(t *testing.T) {
		h := NewUpgradeHandler(newUpgradeDeps(t, s, nil, hub.New()))
		warnings := func(requests int) int {
			t.Helper()
			before := strings.Count(logs.String(), "ws upgrade failed")
			for i := 0; i < requests; i++ {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/connect?key="+k.ID, nil))
				if rec.Code != http.StatusUpgradeRequired {
					t.Fatalf("a plain GET got status %d, want %d", rec.Code, http.StatusUpgradeRequired)
				}
			}
			return strings.Count(logs.String(), "ws upgrade failed") - before
		}
		if n := warnings(1000); n != 10 {
			t.Errorf("1000 failed upgrades wrote %d warnings, want 10", n)
		}
		time.Sleep(time.Second)
		if n := warnings(1000); n != 1 {
			t.Errorf("1000 more a second later wrote %d warnings, want 1", n)
		}
	})
}

// TestUpgradeRefusedWhileDraining: once shutdown starts, new upgrades get a
// plain 503 before any key lookup, instead of a WebSocket that Hub.Add then
// refuses. The bundled client redials within a second of a GoingAway, so
// every draining server sees these.
func TestUpgradeRefusedWhileDraining(t *testing.T) {
	h := NewUpgradeHandler(UpgradeDeps{Draining: func() bool { return true }})
	srv := httptest.NewServer(h)
	defer srv.Close()
	res, err := http.Get(srv.URL + "/v1/connect?key=anything")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("want 503 while draining, got %d", res.StatusCode)
	}
}
