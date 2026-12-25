package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/EthanY33/wirefan/internal/auth"
	"github.com/EthanY33/wirefan/internal/conn"
	"github.com/EthanY33/wirefan/internal/fanout"
	"github.com/EthanY33/wirefan/internal/hub"
	"github.com/EthanY33/wirefan/internal/metrics"
	"github.com/EthanY33/wirefan/internal/ratelimit"
	"github.com/EthanY33/wirefan/internal/registry"
	"github.com/EthanY33/wirefan/internal/server"
	"github.com/EthanY33/wirefan/internal/store"
)

// version is stamped at release time with
// -ldflags "-X main.version=<tag>" (see .github/workflows/release.yml).
// Empty means an unstamped build; buildVersion falls back to the module
// version Go records from VCS, then to "dev".
var version = ""

// buildVersion reports the running binary's version.
func buildVersion() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}

// versionLine is what --version prints: enough to identify a binary in a
// bug report without shell access to the build that produced it.
func versionLine() string {
	return fmt.Sprintf("wirefan %s (%s, %s/%s)", buildVersion(), runtime.Version(), runtime.GOOS, runtime.GOARCH)
}

// appConfig is the full process configuration: the server's network surface
// plus the implementation selections (store, registry, fanout) that main
// wires together before handing deps to server.New.
type appConfig struct {
	srv         server.Config
	logLevel    string      // a key of logLevels
	logFormat   string      // "text" | "json"
	store       string      // "sqlite" | "memory"
	dbPath      string      // sqlite file path; empty means <state-dir>/wirefan.db
	registry    string      // "sync-map" | "sharded"
	fanout      string      // "per-conn" | "sharded"
	policy      string      // "disconnect" | "drop-oldest" | "drop-newest"; empty means "disconnect"
	limits      conn.Limits // a field that is 0 means its default
	showVersion bool        // --version: print versionLine and exit
}

// commandHelp follows the server's flags in what --help prints.
const commandHelp = `
Commands, each with its own --help:
  wirefan db       back up or check the key database
  wirefan keys     create, list or revoke API keys
  wirefan tail     print what is published to a channel
  wirefan publish  publish a message to a channel
`

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	// Only a first argument that is exactly the name of a command runs one.
	// Every other command line goes to the server's flags.
	//
	// A command ignores SIGPIPE. Otherwise Go ends it as soon as it writes to a
	// pipe that nobody reads any more, before it can say what it did not print.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "db":
			signal.Ignore(syscall.SIGPIPE)
			os.Exit(dbCommand(ctx, os.Args[2:], os.Stdout, os.Stderr))
		case "keys":
			signal.Ignore(syscall.SIGPIPE)
			os.Exit(keysCommand(ctx, os.Args[2:], os.Stdout, os.Stderr))
		case "tail":
			signal.Ignore(syscall.SIGPIPE)
			os.Exit(tailCommand(ctx, os.Args[2:], os.Stdout, os.Stderr))
		case "publish":
			signal.Ignore(syscall.SIGPIPE)
			os.Exit(publishCommand(ctx, os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
		}
	}
	cfg, err := parseFlags(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		// The flag package already printed the flags; asking for help is not a failure.
		fmt.Fprint(os.Stderr, commandHelp)
		return
	}
	if err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
	if cfg.showVersion {
		fmt.Println(versionLine())
		return
	}
	setupLogging(os.Stderr, cfg)
	slog.Info("wirefan starting", "version", buildVersion(), "go", runtime.Version())
	if err := run(ctx, cfg); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

// logLevels holds the values --log-level takes.
var logLevels = map[string]slog.Level{
	"debug": slog.LevelDebug,
	"info":  slog.LevelInfo,
	"warn":  slog.LevelWarn,
	"error": slog.LevelError,
}

// setupLogging applies --log-level and --log-format to everything the process
// logs. Text leaves Go's default handler in place and only moves its level, so
// lines keep the shape they had before the flags existed. JSON goes to w.
func setupLogging(w io.Writer, cfg appConfig) {
	level := logLevels[cfg.logLevel]
	if cfg.logFormat == "text" {
		slog.SetLogLoggerLevel(level)
		return
	}
	// SetDefault also routes what the log package prints through the handler.
	// That is net/http reporting a failed Accept or a handler that panicked, so
	// log it as an error. As info, the default, --log-level=warn would hide
	// those lines, and in text it does not.
	slog.SetLogLoggerLevel(slog.LevelError)
	slog.SetDefault(slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level})))
}

// openStore selects the key store per --store. SQLite is the default so
// minted API keys survive restarts; --store=memory keeps the old wipe-on-boot
// behavior for tests and hermetic benchmark cells. The SQLite path is
// resolved to an absolute path because store.NewSQLite rejects relative
// paths (DSN-injection guard).
func openStore(cfg appConfig) (store.Store, error) {
	switch cfg.store {
	case "memory":
		return store.NewMemory(), nil
	case "sqlite":
		p := cfg.dbPath
		if p == "" {
			p = defaultDBPath()
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
			return nil, err
		}
		return store.NewSQLite(abs)
	default:
		return nil, errors.New("unknown store: " + cfg.store)
	}
}

// newRegistry and newFanout select the channel-registry and fanout
// implementations per --registry/--fanout. Each pair implements the same
// interface and is independently tested (the registries share one test
// suite; each fanout has its own tests). The flags exist so the benchmark
// matrix (docs/BENCHMARKS.md) exercises real binaries, not hand-edited
// builds.
func newRegistry(kind string) (registry.Registry, error) {
	switch kind {
	case "sync-map":
		return registry.NewSyncMap(), nil
	case "sharded":
		return registry.NewSharded(), nil
	default:
		return nil, errors.New("unknown registry: " + kind)
	}
}

func newFanout(kind string) (fanout.Fanout, error) {
	switch kind {
	case "per-conn":
		return fanout.NewPerConn(), nil
	case "sharded":
		return fanout.NewShardedPool(runtime.GOMAXPROCS(0)), nil
	default:
		return nil, errors.New("unknown fanout: " + kind)
	}
}

// newPolicy selects what happens to a client that falls behind, per
// --slow-consumer-policy. Only PolicyDisconnect tells the client that it missed
// something, so it is the default, also for an appConfig that names no policy.
func newPolicy(kind string) (conn.Policy, error) {
	switch kind {
	case "", "disconnect":
		return conn.PolicyDisconnect{}, nil
	case "drop-oldest":
		return conn.PolicyDropOldest{}, nil
	case "drop-newest":
		return conn.PolicyDropNewest{}, nil
	default:
		return nil, errors.New("unknown slow-consumer policy: " + kind)
	}
}

// parseKeyIPLimit reads the limit on how much of one API key's budget a single
// client address may use: requests per second from WIREFAN_KEY_IP_RATE and the
// burst from WIREFAN_KEY_IP_BURST. A rate of 0 means no limit, which is the
// default. Like WIREFAN_IP_CAP, a bad value is a warning and never stops the
// server: a bad rate leaves the limit off, and a bad burst counts as unset,
// which means twice the rate.
func parseKeyIPLimit(rawRate, rawBurst string) (rate, burst int) {
	rawRate, rawBurst = strings.TrimSpace(rawRate), strings.TrimSpace(rawBurst)
	if rawRate == "" {
		if rawBurst != "" {
			slog.Warn("WIREFAN_KEY_IP_BURST does nothing without WIREFAN_KEY_IP_RATE", "value", rawBurst)
		}
		return 0, 0
	}
	// 31 bits, so that twice the rate fits in an int on a 32-bit platform too.
	n, err := strconv.ParseInt(rawRate, 10, 31)
	if err != nil || n <= 0 {
		slog.Warn("invalid WIREFAN_KEY_IP_RATE, not limiting client addresses", "value", rawRate)
		return 0, 0
	}
	rate = int(n)
	burst = 2 * rate
	if rawBurst != "" {
		n, err := strconv.ParseInt(rawBurst, 10, 31)
		if err != nil || n <= 0 {
			slog.Warn("invalid WIREFAN_KEY_IP_BURST, using twice the rate", "value", rawBurst, "burst", burst)
			return rate, burst
		}
		burst = int(n)
	}
	return rate, burst
}

func run(ctx context.Context, cfg appConfig) error {
	st, err := openStore(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	adminToken, err := resolveAdminToken()
	if err != nil {
		return err
	}
	signingSecret, err := auth.GenerateSecret()
	if err != nil {
		return err
	}
	reg, err := newRegistry(cfg.registry)
	if err != nil {
		return err
	}
	policy, err := newPolicy(cfg.policy)
	if err != nil {
		return err
	}
	fan, err := newFanout(cfg.fanout)
	if err != nil {
		return err
	}
	// server.Run closes the fanout on graceful shutdown; this defer covers
	// early-error returns before Run starts. Close is idempotent.
	defer func() { _ = fan.Close() }()
	limits := cfg.limits.WithDefaults()
	rl := ratelimit.New(limits.KeyRate, limits.KeyBurst, time.Hour)
	defer rl.Close()
	// Off, and nil, unless the operator set it. Client addresses come and go
	// far more than keys do, so an idle one is forgotten sooner.
	var keyIPLimit *ratelimit.Limiter
	if rate, burst := parseKeyIPLimit(os.Getenv("WIREFAN_KEY_IP_RATE"), os.Getenv("WIREFAN_KEY_IP_BURST")); rate > 0 {
		keyIPLimit = ratelimit.New(rate, burst, 10*time.Minute)
		defer keyIPLimit.Close()
	}
	h := hub.New()
	s := server.New(cfg.srv, server.Deps{
		Store:         st,
		AdminToken:    adminToken,
		Registry:      reg,
		SigningSecret: signingSecret,
		Fanout:        fan,
		RateLimit:     rl,
		KeyIPLimit:    keyIPLimit,
		Policy:        policy,
		Hub:           h,
		Limits:        limits,
	})
	// Stats publisher: emits live gauges on the _wirefan-stats channel.
	// Every value, channel count included, comes from the same collectors
	// /metrics exposes, so the stats channel and the Prometheus endpoint
	// cannot report different numbers.
	metrics.SetChannelSource(reg.Len)
	go hub.PublishStatsLoop(ctx, reg, 5*time.Second, metrics.SnapshotBasic)
	// Channel GC: removes channels that have lost all their subscribers.
	// Sub.Subscribe verifies Deleted under SubsMu, so the GC and a racing
	// subscribe synchronise correctly without needing a registry-wide lock.
	go registry.SweepLoop(ctx, reg, registry.DefaultSweepInterval)
	return s.Run(ctx)
}

// resolveAdminToken returns the admin bearer token for /v1/keys, in priority
// order:
//
//  1. WIREFAN_ADMIN_TOKEN environment variable, if non-empty. The operator is
//     responsible for keeping the value out of process-listing tools.
//  2. The contents of $WIREFAN_STATE_DIR/admin.token (or
//     ./var/admin.token), if the file exists.
//  3. A freshly-generated 32-byte hex token, written to that file with mode
//     0600 so subsequent boots reuse it.
//
// The token is never logged. Operators retrieve it by reading the file or
// supplying it via env. This replaces the previous behavior of logging the
// freshly-generated token at slog.Info on every boot, which leaked it to
// journald / container stdout / log aggregators.
func resolveAdminToken() (string, error) {
	t, tokenPath, err := findAdminToken(stateDirPath())
	if err != nil || t != "" {
		return t, err
	}
	if _, err := ensureStateDir(); err != nil {
		return "", err
	}
	t, err = auth.GenerateSecret()
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(tokenPath, []byte(t), 0o600); err != nil {
		return "", err
	}
	slog.Info("admin token written", "path", tokenPath)
	return t, nil
}

// findAdminToken is the half of resolveAdminToken that only reads, for
// `wirefan keys` to share. source says where the token is from. When there is
// no token yet, token is empty and source is the file that would hold it.
func findAdminToken(stateDir string) (token, source string, err error) {
	if t := os.Getenv("WIREFAN_ADMIN_TOKEN"); t != "" {
		return t, "$WIREFAN_ADMIN_TOKEN", nil
	}
	source = filepath.Join(stateDir, "admin.token")
	data, err := os.ReadFile(source)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", source, err
	}
	// Trim trailing newline if the file was hand-edited.
	return strings.TrimRight(string(data), "\n\r "), source, nil
}

// stateDirPath is the state directory: $WIREFAN_STATE_DIR, falling back to
// ./var. It may not exist yet.
func stateDirPath() string {
	if dir := os.Getenv("WIREFAN_STATE_DIR"); dir != "" {
		return dir
	}
	return "var"
}

// defaultDBPath is the key database when --db-path does not name one.
func defaultDBPath() string {
	return filepath.Join(stateDirPath(), "wirefan.db")
}

// ensureStateDir creates the state directory with 0700 so only the service
// user can read the admin token and key database it will contain.
func ensureStateDir() (string, error) {
	dir := stateDirPath()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// parseFlags binds the listener and origin policy from CLI flags. Default
// for --listen preserves the pre-flag :8080 behavior. The admin listener
// defaults to 127.0.0.1:6060 so /metrics and /debug/pprof/* are no longer
// reachable from a misconfigured ingress that bypasses the reverse proxy.
//
// --allowed-origins is required: refusing to start when an entry matches
// every origin ("*", "**", "https://*", ...) outside --dev makes "skip origin check" an explicit choice rather than the
// silent default it used to be.
//
// The resource limits default to what 1.0 had built in. docs/DEPLOY.md,
// "Tuning limits", says what raising each one costs.
func parseFlags(args []string) (appConfig, error) {
	fs := flag.NewFlagSet("wirefan", flag.ContinueOnError)
	addr := fs.String("listen", ":8080", "public listener address (WS, /v1/auth/sign, /v1/publish, /v1/health, /v1/ready, static client)")
	adminAddr := fs.String("admin-addr", "127.0.0.1:6060", "admin listener address (/metrics, /debug/pprof/*, /v1/keys); empty disables")
	origins := fs.String("allowed-origins", "", "comma-separated WebSocket Origin allowlist (e.g. https://example.com,https://staging.example.com); patterns that match every origin, such as '*', are rejected outside --dev")
	dev := fs.Bool("dev", false, "developer mode: permits --allowed-origins=*")
	logLevel := fs.String("log-level", "info", "lowest level to log: debug, info, warn or error")
	logFormat := fs.String("log-format", "text", "log line format on stderr: text or json (one object per line)")
	storeKind := fs.String("store", "sqlite", "key store backend: sqlite (persistent, default) or memory (wiped on restart)")
	dbPath := fs.String("db-path", "", "sqlite database file (default <state-dir>/wirefan.db; state dir is $WIREFAN_STATE_DIR or ./var)")
	registryKind := fs.String("registry", "sync-map", "channel registry implementation: sync-map or sharded")
	fanoutKind := fs.String("fanout", "per-conn", "fanout implementation: per-conn or sharded (worker pool sized to GOMAXPROCS)")
	policyKind := fs.String("slow-consumer-policy", "disconnect", "what happens to a client that falls behind: disconnect closes it, drop-oldest and drop-newest keep it connected and drop messages without telling it")
	limits := conn.Limits{}.WithDefaults()
	limitFlags := []struct {
		name     string
		value    *int
		min, max int
		usage    string
	}{
		{"key-rate", &limits.KeyRate, 1, 1_000_000, "publishes, subscribes and unsubscribes per second for one API key, all its connections and /v1/publish together"},
		{"key-burst", &limits.KeyBurst, 1, 4096, "publishes, subscribes and unsubscribes one API key may send at once"},
		{"conn-publish-rate", &limits.ConnPublishRate, 1, 1_000_000, "publishes per second for one connection"},
		{"conn-publish-burst", &limits.ConnPublishBurst, 1, 4096, "how many publishes one connection may send at once"},
		{"max-channels-per-conn", &limits.MaxChannelsPerConn, 1, 4096, "channels one connection may be subscribed to"},
		{"max-subscribers-per-channel", &limits.MaxSubscribersPerChannel, 1, 1_000_000, "connections that may be subscribed to one channel"},
		{"max-frame-bytes", &limits.MaxFrameBytes, 1024, 1 << 20, "size in bytes of the largest message a client may send, and of the largest /v1/publish body"},
	}
	for _, f := range limitFlags {
		fs.IntVar(f.value, f.name, *f.value, fmt.Sprintf("%s, %d to %d", f.usage, f.min, f.max))
	}
	showVersion := fs.Bool("version", false, "print the version and exit")
	if err := fs.Parse(args); err != nil {
		return appConfig{}, err
	}
	if fs.NArg() > 0 {
		return appConfig{}, fmt.Errorf("unexpected argument %q: flags stop at the first non-flag argument, use --flag=value, and --allowed-origins is comma-separated", fs.Arg(0))
	}
	if *showVersion {
		return appConfig{showVersion: true}, nil
	}
	if _, ok := logLevels[*logLevel]; !ok {
		return appConfig{}, errors.New("--log-level must be debug, info, warn or error")
	}
	if *logFormat != "text" && *logFormat != "json" {
		return appConfig{}, errors.New("--log-format must be text or json")
	}
	if *storeKind != "sqlite" && *storeKind != "memory" {
		return appConfig{}, errors.New("--store must be sqlite or memory")
	}
	if *registryKind != "sync-map" && *registryKind != "sharded" {
		return appConfig{}, errors.New("--registry must be sync-map or sharded")
	}
	if *fanoutKind != "per-conn" && *fanoutKind != "sharded" {
		return appConfig{}, errors.New("--fanout must be per-conn or sharded")
	}
	if *policyKind != "disconnect" && *policyKind != "drop-oldest" && *policyKind != "drop-newest" {
		return appConfig{}, errors.New("--slow-consumer-policy must be disconnect, drop-oldest or drop-newest")
	}
	for _, f := range limitFlags {
		if *f.value < f.min || *f.value > f.max {
			return appConfig{}, fmt.Errorf("--%s must be from %d to %d, not %d", f.name, f.min, f.max, *f.value)
		}
	}
	if *origins == "" {
		return appConfig{}, errors.New("--allowed-origins is required (use --allowed-origins=https://your.host or pass --dev with --allowed-origins=*)")
	}
	parts := strings.Split(*origins, ",")
	cleaned := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		cleaned = append(cleaned, p)
	}
	if len(cleaned) == 0 {
		return appConfig{}, errors.New("--allowed-origins parsed to empty list")
	}
	for _, o := range cleaned {
		// coder/websocket matches each pattern with path.Match against the
		// Origin host, or against scheme://host when the pattern contains
		// "://". Test it the same way against a host that cannot be a real
		// origin: a match means the pattern admits every origin.
		probes := []string{"wirefan-origin-probe.invalid"}
		if strings.Contains(o, "://") {
			// Scheme-restricted wildcards such as http://* or ws://* admit
			// every origin of that scheme, so probe each scheme in turn.
			probes = []string{
				"https://wirefan-origin-probe.invalid",
				"http://wirefan-origin-probe.invalid",
				"wss://wirefan-origin-probe.invalid",
				"ws://wirefan-origin-probe.invalid",
			}
		}
		matchAll := false
		for _, probe := range probes {
			m, err := path.Match(strings.ToLower(o), probe)
			if err != nil {
				return appConfig{}, fmt.Errorf("--allowed-origins entry %q is not a valid pattern: %w", o, err)
			}
			matchAll = matchAll || m
		}
		if matchAll && !*dev {
			if o == "*" {
				return appConfig{}, errors.New("--allowed-origins=* requires --dev")
			}
			return appConfig{}, fmt.Errorf("--allowed-origins entry %q matches every origin and requires --dev", o)
		}
	}
	return appConfig{
		srv: server.Config{
			Addr:           *addr,
			AdminAddr:      *adminAddr,
			AllowedOrigins: cleaned,
		},
		logLevel:  *logLevel,
		logFormat: *logFormat,

		store:    *storeKind,
		dbPath:   *dbPath,
		registry: *registryKind,
		fanout:   *fanoutKind,
		policy:   *policyKind,
		limits:   limits,
	}, nil
}
