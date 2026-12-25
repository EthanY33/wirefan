package server

import (
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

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
	"golang.org/x/time/rate"
)

// defaultIPCap is the per-source-IP active-connection ceiling. Anyone trying
// to open more than this many sockets from the same IP gets 429s. Sized to
// be well above what a real human juggling browser tabs would generate, but
// well below the kind of fan-out a single phantom-conn loop can issue.
// Override with WIREFAN_IP_CAP (load generators and single-NAT deployments
// legitimately exceed 200 conns per IP).
const defaultIPCap = 200

// ipv6CapPrefixBits is the IPv6 prefix length the per-IP cap counts as one
// client. A single subscriber line is routinely delegated a whole /64 and
// can source connections from any address in it (privacy extensions rotate
// through it on their own), so per-address keying let one client open
// unbounded sockets.
const ipv6CapPrefixBits = 64

// ipCapKey maps a client IP, as returned by clientIP, to its per-IP cap
// bucket: the full address for IPv4, the /64 prefix for IPv6. An
// IPv4-mapped IPv6 address is unmapped first so it counts as the IPv4
// client it is; its /64 would be ::/64, one bucket shared by every mapped
// client. A value that does not parse (clientIP's raw RemoteAddr fallback)
// is its own bucket, as before.
func ipCapKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.Unmap()
	if a.Is4() {
		return a.String()
	}
	p, err := a.WithZone("").Prefix(ipv6CapPrefixBits)
	if err != nil {
		return ip
	}
	return p.String()
}

// parseIPCap resolves the per-IP cap from a WIREFAN_IP_CAP value, mirroring
// the parse-once-at-startup pattern of WIREFAN_TRUSTED_PROXIES. Empty,
// non-numeric, or non-positive values fall back to the default with a
// warning rather than blocking boot on a typo.
func parseIPCap(raw string) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultIPCap
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		slog.Warn("invalid WIREFAN_IP_CAP, using default", "value", sanitizeLogValue(raw), "default", defaultIPCap)
		return defaultIPCap
	}
	return n
}

// UpgradeDeps bundles dependencies for /v1/connect. AllowedOrigins and
// ReplayCache are upgrade-specific (origin allowlist and the server-wide
// jti cache) — the remaining fields mirror server.Deps.
type UpgradeDeps struct {
	Store          store.Store
	AllowedOrigins []string
	Registry       registry.Registry
	SigningSecret  string
	ReplayCache    *auth.ReplayCache
	Fanout         fanout.Fanout
	RateLimit      *ratelimit.Limiter
	KeyIPLimit     *ratelimit.Limiter // optional, as in server.Deps
	Policy         conn.Policy
	Hub            *hub.Hub
	Limits         conn.Limits // optional, as in server.Deps
	// Draining reports whether shutdown has started; nil means never. While
	// it is true, upgrades get a 503 before any other check.
	Draining func() bool
}

type UpgradeHandler struct {
	deps           UpgradeDeps
	trustedProxies []netip.Prefix
	upgradeFailed  rate.Sometimes // limits the warnings about failed upgrades

	ipMu    sync.Mutex
	ipCount map[string]int
	ipCap   int
}

func NewUpgradeHandler(deps UpgradeDeps) *UpgradeHandler {
	return &UpgradeHandler{
		deps:           deps,
		trustedProxies: parseTrustedProxies(os.Getenv("WIREFAN_TRUSTED_PROXIES")),
		upgradeFailed:  rate.Sometimes{First: 10, Interval: time.Second},
		ipCount:        map[string]int{},
		ipCap:          parseIPCap(os.Getenv("WIREFAN_IP_CAP")),
	}
}

// sanitizeLogValue puts a '?' in place of every control character except a tab,
// and in place of every Unicode noncharacter, such as U+FFFE.
// CR and LF could let an attacker inject a fake log line via reflected headers.
// U+0080 to U+009F and the noncharacters have to go too, because the JSON handler
// writes them as they are and journalctl hides a line that holds one. Some
// terminals also obey U+0080 to U+009F.
// Returns the value unchanged when no such characters appear, which is the
// hot path for clean errors. Limited to 1 KiB so a giant request header
// can't blow up the log volume on a sustained 4xx loop.
func sanitizeLogValue(s string) string {
	const max = 1024
	if len(s) > max {
		s = s[:max]
	}
	clean := true
	for _, r := range s {
		if r != '\t' && unicode.In(r, unicode.Cc, unicode.Noncharacter_Code_Point) {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r != '\t' && unicode.In(r, unicode.Cc, unicode.Noncharacter_Code_Point) {
			out = append(out, '?')
			continue
		}
		out = append(out, r)
	}
	return string(out)
}

// parseTrustedProxies turns a comma-separated CIDR / single-IP list into
// netip.Prefix values. Bare IPs (e.g. "127.0.0.1") become /32 or /128. An
// entry that is neither is ignored with a warning, not an error: a server
// that starts with a typo today has to keep starting within 1.x. The warning
// says what the typo costs, because nothing else does: every client behind
// that proxy counts against the proxy's own address, in the per-IP cap and in
// the limit WIREFAN_KEY_IP_RATE sets. This runs once, when the server is
// built, so each bad entry warns once per start.
func parseTrustedProxies(raw string) []netip.Prefix {
	if raw == "" {
		return nil
	}
	var prefixes []netip.Prefix
	for _, s := range strings.Split(raw, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if p, err := netip.ParsePrefix(s); err == nil {
			prefixes = append(prefixes, p)
			continue
		}
		if a, err := netip.ParseAddr(s); err == nil {
			bits := 32
			if a.Is6() {
				bits = 128
			}
			if p, err := a.Prefix(bits); err == nil {
				prefixes = append(prefixes, p)
				continue
			}
		}
		slog.Warn("invalid WIREFAN_TRUSTED_PROXIES entry, ignoring it", "entry", sanitizeLogValue(s),
			"effect", "connections through that proxy all count against its own address in the per-IP cap and in WIREFAN_KEY_IP_RATE")
	}
	return prefixes
}

func addrInPrefixes(a netip.Addr, prefixes []netip.Prefix) bool {
	if !a.IsValid() {
		return false
	}
	for _, p := range prefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// stripHostPort handles "1.2.3.4:5678", "[::1]:5678", "[::1]", and "::1".
// Returns the address part as a netip.Addr, plus the original string form.
func stripHostPort(s string) (netip.Addr, string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return netip.Addr{}, "", false
	}
	host := s
	if strings.HasPrefix(s, "[") {
		if end := strings.LastIndex(s, "]"); end > 0 {
			host = s[1:end]
		}
	} else if i := strings.LastIndex(s, ":"); i > 0 && strings.Count(s, ":") == 1 {
		// IPv4 with port. Bare IPv6 has multiple colons; leave it alone.
		host = s[:i]
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, host, false
	}
	return a, host, true
}

// clientIP returns a best-effort source IP. When the request's RemoteAddr is
// in trustedProxies, the X-Forwarded-For header is consulted using the
// rightmost-untrusted-hop algorithm: walk the XFF list right to left and
// return the first hop whose IP is not in trustedProxies. This is the
// algorithm called for in CWE-348 mitigations (do NOT use the leftmost
// entry — clients can pick that themselves).
//
// The list is every X-Forwarded-For header line joined in order, which is
// what repeated lines of a list header mean. Header.Get would return only
// the first line, and a proxy that adds its hop as a new line (HAProxy's
// "option forwardfor") leaves a client-sent line first: the walk then saw
// only what the client wrote.
func clientIP(r *http.Request, trustedProxies []netip.Prefix) string {
	raAddr, raStr, raOk := stripHostPort(r.RemoteAddr)
	if !raOk {
		return r.RemoteAddr
	}
	if len(trustedProxies) == 0 || !addrInPrefixes(raAddr, trustedProxies) {
		return raStr
	}
	xff := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
	if xff == "" {
		return raStr
	}
	hops := strings.Split(xff, ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hopAddr, hopStr, ok := stripHostPort(hops[i])
		if !ok {
			continue
		}
		if !addrInPrefixes(hopAddr, trustedProxies) {
			return hopStr
		}
	}
	// Every XFF hop was trusted; treat the leftmost as the originator.
	if leftAddr, leftStr, ok := stripHostPort(hops[0]); ok {
		_ = leftAddr
		return leftStr
	}
	return raStr
}

// refuse answers a /v1/connect request that gets no WebSocket. The header lets
// a page on another origin read why: a browser tells a page nothing about a
// refused upgrade, so the JS client asks again with a plain GET, and without
// the header it could not tell a revoked key from a server that is down. "*"
// is safe here, because these replies hold no secret, and a page has to know a
// key id already to learn from them whether it works.
func refuse(w http.ResponseWriter, msg string, status int) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	http.Error(w, msg, status)
}

func (h *UpgradeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.deps.Draining != nil && h.deps.Draining() {
		metrics.UpgradeRej.WithLabelValues("draining").Inc()
		refuse(w, "draining", http.StatusServiceUnavailable)
		return
	}
	keyID := r.URL.Query().Get("key")
	if keyID == "" {
		metrics.UpgradeRej.WithLabelValues("bad_key").Inc()
		refuse(w, "missing key", http.StatusUnauthorized)
		return
	}
	k, err := h.deps.Store.LookupKey(r.Context(), keyID)
	if err != nil && !errors.Is(err, store.ErrKeyNotFound) {
		// The store could not answer, which says nothing about the key. A
		// 401 here told the client its key was bad and counted a storage
		// fault as key guessing, with no log line pointing at the store. A
		// lookup that failed only because the client went away (its request
		// context ended) is not a store fault: nobody reads the response,
		// and it is neither counted nor logged.
		if r.Context().Err() == nil {
			metrics.UpgradeRej.WithLabelValues("store_error").Inc()
			slog.Error("upgrade: lookup key", "err", err)
		}
		refuse(w, "key store unavailable", http.StatusServiceUnavailable)
		return
	}
	if err != nil || k.RevokedAt != nil {
		metrics.UpgradeRej.WithLabelValues("bad_key").Inc()
		refuse(w, "invalid key", http.StatusUnauthorized)
		return
	}

	// Per-source-IP active-connection cap. Phantom-conn loops are the threat
	// model; we count ALL conns on the IP, not just phantom ones (a real
	// browser will only ever have a couple of tabs open at once, so the
	// distinction doesn't matter in practice). IPv6 clients are counted by
	// their /64 (see ipCapKey).
	ip := ipCapKey(clientIP(r, h.trustedProxies))
	h.ipMu.Lock()
	if h.ipCount[ip] >= h.ipCap {
		h.ipMu.Unlock()
		metrics.UpgradeRej.WithLabelValues("phantom_cap").Inc()
		refuse(w, "too many connections from this IP", http.StatusTooManyRequests)
		return
	}
	h.ipCount[ip]++
	h.ipMu.Unlock()
	defer func() {
		h.ipMu.Lock()
		h.ipCount[ip]--
		if h.ipCount[ip] <= 0 {
			delete(h.ipCount, ip)
		}
		h.ipMu.Unlock()
	}()

	opts := &websocket.AcceptOptions{OriginPatterns: h.deps.AllowedOrigins}
	c, err := websocket.Accept(w, r, opts)
	if err != nil {
		if !errors.Is(err, http.ErrAbortHandler) {
			// Whoever knows a key id can get here as often as they like, and
			// journald drops what a service logs above a rate. A line for each
			// failure would cost the audit lines that come in between.
			h.upgradeFailed.Do(func() {
				slog.Warn("ws upgrade failed", "err", sanitizeLogValue(err.Error()))
			})
		}
		return
	}
	sid := ulid.Make().String()
	_ = conn.Run(r.Context(), c, sid, k.ID, conn.Deps{
		Scopes:        k.Scopes,
		Registry:      h.deps.Registry,
		SigningSecret: h.deps.SigningSecret,
		ReplayCache:   h.deps.ReplayCache,
		Fanout:        h.deps.Fanout,
		RateLimit:     h.deps.RateLimit,
		KeyIPLimit:    h.deps.KeyIPLimit,
		IPKey:         ip,
		Policy:        h.deps.Policy,
		Hub:           h.deps.Hub,
		Limits:        h.deps.Limits,
	})
}
