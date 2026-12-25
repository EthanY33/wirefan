package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/pprof"
	"time"

	"github.com/EthanY33/wirefan/internal/auth"
	"github.com/EthanY33/wirefan/internal/conn"
	"github.com/EthanY33/wirefan/internal/fanout"
	"github.com/EthanY33/wirefan/internal/hub"
	"github.com/EthanY33/wirefan/internal/metrics"
	"github.com/EthanY33/wirefan/internal/ratelimit"
	"github.com/EthanY33/wirefan/internal/registry"
	"github.com/EthanY33/wirefan/internal/store"
	"github.com/EthanY33/wirefan/web"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Config controls the network surface and origin policy. addr is the
// public-facing listener (WS, /v1/auth/sign, /v1/publish, health, static client).
// adminAddr is a separate listener for /metrics, /debug/pprof/*, and
// /v1/keys — keep this on loopback or an internal VLAN. allowedOrigins
// is the OriginPatterns slice handed to coder/websocket for the
// /v1/connect upgrade; "*" disables origin checking and should only
// appear in dev mode.
type Config struct {
	Addr           string
	AdminAddr      string
	AllowedOrigins []string
}

// Deps bundles the long-lived dependencies a Server stitches together. All
// fields are required except KeyIPLimit, where nil means one client address may
// use up the whole budget of an API key (see conn.Deps), and Limits, where a
// field that is 0 means its default.
type Deps struct {
	Store         store.Store
	AdminToken    string
	Registry      registry.Registry
	SigningSecret string
	Fanout        fanout.Fanout
	RateLimit     *ratelimit.Limiter
	KeyIPLimit    *ratelimit.Limiter
	Policy        conn.Policy
	Hub           *hub.Hub
	Limits        conn.Limits
}

type Server struct {
	cfg         Config
	health      *HealthHandler
	mux         *http.ServeMux
	adminMux    *http.ServeMux
	srv         *http.Server
	adminSrv    *http.Server
	store       store.Store
	hub         *hub.Hub
	fan         fanout.Fanout
	replayCache *auth.ReplayCache
	// drainGrace bounds Hub.Drain on shutdown, and listenerGrace bounds each
	// listener's Shutdown after it. They are separate so a drain that uses
	// its whole window cannot leave the listeners an expired context.
	// Fields rather than constants so tests can shorten them.
	drainGrace    time.Duration
	listenerGrace time.Duration
}

// requestReadTimeout bounds reading one whole request, headers and body, on
// both listeners. Every request body wirefan accepts is one JSON object of at
// most 64 KiB (/v1/auth/sign, /v1/keys) or --max-frame-bytes (/v1/publish), so
// 15 s is generous for a real client and still reaps a peer that declares a body
// and never sends it. Tests shorten it on the http.Server that New returns.
const requestReadTimeout = 15 * time.Second

// responseWriteTimeout bounds writing one response on the public listener.
// The largest response is a static file of about 62 KB, so 30 s is generous
// for a real client and still reaps a peer that sends requests and never
// reads the answers. Tests shorten it on the http.Server that New returns.
const responseWriteTimeout = 30 * time.Second

// New builds the public and admin muxes. The admin listener is created
// only when cfg.AdminAddr is non-empty.
func New(cfg Config, deps Deps) *Server {
	rc := auth.NewReplayCache()
	s := &Server{
		cfg:         cfg,
		health:      NewHealthHandler(),
		mux:         http.NewServeMux(),
		adminMux:    http.NewServeMux(),
		store:       deps.Store,
		hub:         deps.Hub,
		fan:         deps.Fanout,
		replayCache: rc,

		drainGrace:    30 * time.Second,
		listenerGrace: 5 * time.Second,
	}

	rest := NewRestHandler(RestDeps{
		Store:         deps.Store,
		AdminToken:    deps.AdminToken,
		SigningSecret: deps.SigningSecret,
		Hub:           deps.Hub,
		Registry:      deps.Registry,
		Fanout:        deps.Fanout,
		RateLimit:     deps.RateLimit,
		Limits:        deps.Limits,
		Draining:      s.health.Draining,
	})

	// Public listener: health, readiness, /v1/connect (WS), /v1/auth/sign,
	// /v1/publish, static client.
	s.mux.Handle("/v1/health", s.health)
	s.mux.Handle("GET /v1/ready", NewReadyHandler(deps.Store, s.health.Draining))
	rest.RegisterPublic(s.mux)
	s.mux.Handle("/v1/connect", NewUpgradeHandler(UpgradeDeps{
		Store:          deps.Store,
		AllowedOrigins: cfg.AllowedOrigins,
		Registry:       deps.Registry,
		SigningSecret:  deps.SigningSecret,
		ReplayCache:    rc,
		Fanout:         deps.Fanout,
		RateLimit:      deps.RateLimit,
		KeyIPLimit:     deps.KeyIPLimit,
		Policy:         deps.Policy,
		Hub:            deps.Hub,
		Limits:         deps.Limits,
		Draining:       s.health.Draining,
	}))
	s.mux.Handle("/", http.FileServerFS(web.Files))

	// Admin listener: metrics, pprof, key management. Only the /v1/keys
	// routes check the admin bearer token (requireAdmin). /metrics and
	// /debug/pprof/* have no auth of their own: the only thing protecting
	// them is that this listener is separate from the public one and bound
	// to loopback or an internal network, so AdminAddr must never be public.
	metrics.Register()
	s.adminMux.Handle("/metrics", promhttp.Handler())
	s.adminMux.HandleFunc("/debug/pprof/", pprof.Index)
	s.adminMux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	s.adminMux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	s.adminMux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	s.adminMux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	rest.RegisterAdmin(s.adminMux)

	// ReadHeaderTimeout caps how long a peer can dribble in request headers
	// (slowloris). ReadTimeout caps the whole request, body included. Without
	// it net/http clears the read deadline once the headers are parsed, so a
	// request that declared a Content-Length and never sent the body held
	// its connection for as long as the peer liked, outside the per-IP cap
	// (which only counts accepted WebSockets). It does not reach WebSockets:
	// net/http clears the read deadline before the handler of a request with
	// no body runs, and Hijack clears every deadline on the connection.
	// IdleTimeout reaps keep-alive connections that never send another
	// request. WriteTimeout is set on the public listener so a peer that
	// never reads its responses cannot pin a handler in Write. It does not
	// reach WebSockets either: Hijack clears every deadline on the
	// connection, and WebSocket writes carry their own per-message deadlines
	// (see internal/conn/conn.go). It is left unset on the admin listener
	// because net/http/pprof profile and trace write for ?seconds= and
	// refuse durations past WriteTimeout, and that listener is private.
	// ConnContext puts each request's TCP connection in its context, so
	// conn.Run can close a WebSocket's socket when coder/websocket cannot
	// (a close handshake stuck on a peer that stalled mid-frame).
	s.srv = &http.Server{
		Addr:              cfg.Addr,
		Handler:           s.mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       requestReadTimeout,
		WriteTimeout:      responseWriteTimeout,
		IdleTimeout:       120 * time.Second,
		ConnContext:       conn.WithNetConn,
	}
	if cfg.AdminAddr != "" {
		s.adminSrv = &http.Server{
			Addr:              cfg.AdminAddr,
			Handler:           s.adminMux,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       requestReadTimeout,
			IdleTimeout:       120 * time.Second,
		}
	}
	return s
}

// ReplayCache exposes the per-Server token replay cache so the caller can
// run a periodic Sweep goroutine. Public so cmd/wirefan/main.go can drive
// the sweeper without exporting a separate accessor.
func (s *Server) ReplayCache() *auth.ReplayCache { return s.replayCache }

func (s *Server) Run(ctx context.Context) error {
	errc := make(chan error, 2)
	go func() {
		slog.Info("public listening", "addr", s.cfg.Addr)
		if err := s.srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	if s.adminSrv != nil {
		go func() {
			slog.Info("admin listening", "addr", s.cfg.AdminAddr)
			if err := s.adminSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}()
	}
	go s.sweepReplayCache(ctx)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}

	s.health.SetDraining(true)
	s.hub.Drain(context.Background(), s.drainGrace)
	if s.adminSrv != nil {
		_ = s.shutdownListener(s.adminSrv)
	}
	err := s.shutdownListener(s.srv)
	// Stop fanout workers last. From SetDraining on, /v1/connect and
	// /v1/publish answer 503 and Hub.Add refuses conns, but a conn Drain
	// force-closed can still be inside a publish until its pumps exit, and so
	// can a /v1/publish request that came in before, and ShardedPool's
	// Broadcast is a silent no-op after Close while metrics still count the
	// publish as delivered. Once the listener is down and Drain has returned no
	// new broadcast can arrive, and Close waits for queued ones so the
	// goroutine-leak invariant still holds.
	if s.fan != nil {
		_ = s.fan.Close()
	}
	return err
}

// shutdownListener stops srv, giving in-flight HTTP requests listenerGrace
// to finish. Running out of time is not a failure: whatever is still open
// is closed, and the process is stopping anyway. (WebSocket conns are
// hijacked, so net/http no longer tracks them; Drain has handled those.)
func (s *Server) shutdownListener(srv *http.Server) error {
	ctx, cancel := context.WithTimeout(context.Background(), s.listenerGrace)
	defer cancel()
	err := srv.Shutdown(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		slog.Warn("listener shutdown timed out; closing its remaining connections", "addr", srv.Addr)
		return srv.Close()
	}
	return err
}

// sweepReplayCache evicts expired token jti entries every minute. Memory in
// the cache is bounded by the issuance rate * token lifetime (5 minutes by
// default), so a sweep cadence of one minute gives at most ~5 minutes of
// expired entries before reclamation. Loops until ctx is canceled.
func (s *Server) sweepReplayCache(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.replayCache.Sweep()
		}
	}
}
