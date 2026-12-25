package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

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
)

// maxAdminBodyBytes caps inbound JSON for admin POST handlers. The admin
// surface only takes the name of a key and its scopes, a few KiB at most, so
// 64 KiB is well above legitimate use and well below the heap pressure
// an attacker could induce by spamming /v1/keys with multi-MB bodies.
const maxAdminBodyBytes = 1 << 16

// maxScopePrefixes caps the channel_prefixes of a key, because every subscribe
// and publish on the key is compared with all of them.
const maxScopePrefixes = 32

// The old secret of a key works for this long after a rotate. The default gives
// the operator a day to hand the new one to the app server.
const (
	defaultRotateGrace = 24 * time.Hour
	maxRotateGrace     = 720 * time.Hour
)

// RestDeps bundles dependencies for the REST endpoints. Registry, Fanout,
// RateLimit, Limits and Draining are for /v1/publish; the fields mirror
// server.Deps, apart from Draining.
type RestDeps struct {
	Store         store.Store
	AdminToken    string
	SigningSecret string
	Hub           *hub.Hub // tracks live WebSocket conns; revoking a key closes the conns opened with it
	Registry      registry.Registry
	Fanout        fanout.Fanout
	RateLimit     *ratelimit.Limiter
	Limits        conn.Limits // optional, as in server.Deps
	// Draining reports whether shutdown has started; nil means never. While
	// it is true, publishes get a 503 before any other check.
	Draining func() bool
}

type RestHandler struct {
	deps RestDeps
}

// NewRestHandler wires the REST endpoints.
func NewRestHandler(deps RestDeps) *RestHandler {
	return &RestHandler{deps: deps}
}

// keyView is the public projection of store.Key returned by GET /v1/keys.
// Crucially it omits both secret hashes. A hash is unsalted SHA-256 over a
// 256-bit random secret, which is the right construction here: the input
// is full-entropy random rather than a human password, so there is nothing
// for a dictionary attack to exploit. The hash is still server-internal
// and has no business appearing in an admin list response.
type keyView struct {
	ID        string       `json:"id"`
	Name      string       `json:"name"`
	Scopes    *auth.Scopes `json:"scopes,omitempty"` // absent for a key with full access
	CreatedAt time.Time    `json:"created_at"`
	PrevUntil *time.Time   `json:"previous_valid_until,omitempty"` // absent unless the key has two secrets
	RevokedAt *time.Time   `json:"revoked_at,omitempty"`
}

func toKeyView(k store.Key) keyView {
	return keyView{
		ID: k.ID, Name: k.Name, Scopes: k.Scopes,
		CreatedAt: k.CreatedAt, PrevUntil: previousValidUntil(k), RevokedAt: k.RevokedAt,
	}
}

// Register mounts both public and admin endpoints on a single mux. Kept
// for callers that don't separate the two listeners.
func (h *RestHandler) Register(mux *http.ServeMux) {
	h.RegisterPublic(mux)
	h.RegisterAdmin(mux)
}

// RegisterPublic mounts endpoints reachable on the public listener. Each one
// checks the caller's API key itself (authKey).
func (h *RestHandler) RegisterPublic(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/auth/sign", h.sign)
	mux.HandleFunc("POST /v1/publish", h.publish)
}

// RegisterAdmin mounts admin-only endpoints. The handlers gate themselves
// with requireAdmin, but operators should additionally bind these on a
// separate non-public listener (--admin-addr) so a misconfigured ingress
// can't expose them by accident.
func (h *RestHandler) RegisterAdmin(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/keys", h.requireAdmin(h.create))
	mux.HandleFunc("GET /v1/keys", h.requireAdmin(h.list))
	mux.HandleFunc("DELETE /v1/keys/{id}", h.requireAdmin(h.revoke))
	mux.HandleFunc("POST /v1/keys/{id}/rotate", h.requireAdmin(h.rotate))
}

func (h *RestHandler) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ah := r.Header.Get("Authorization")
		const p = "Bearer "
		if !strings.HasPrefix(ah, p) {
			refuseAdmin(w, r)
			return
		}
		got := []byte(ah[len(p):])
		want := []byte(h.deps.AdminToken)
		if len(got) != len(want) || subtle.ConstantTimeCompare(got, want) != 1 {
			refuseAdmin(w, r)
			return
		}
		next(w, r)
	}
}

// refuseAdmin answers a request without the right admin token. The path needs
// sanitizeLogValue because anybody who reaches the listener can choose it.
func refuseAdmin(w http.ResponseWriter, r *http.Request) {
	audit(r, slog.LevelWarn, "admin.auth_failed", "method", r.Method, "path", sanitizeLogValue(r.URL.Path))
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

// audit logs one admin event. docs/DEPLOY.md section 10 lists the events and
// how to find them by the audit=true they all carry. The address is always
// RemoteAddr: the admin listener is not behind the proxy, so there an
// X-Forwarded-For header is only what the caller wrote. attrs must never hold
// a key secret, the admin token or a token somebody presented.
//
// Refused credentials on the public listener are not events. Anybody can send
// those, so they stay out of the log; refused upgrades are counted instead.
func audit(r *http.Request, level slog.Level, event string, attrs ...any) {
	attrs = append([]any{"audit", true, "remote_addr", r.RemoteAddr}, attrs...)
	slog.Log(r.Context(), level, event, attrs...)
}

// writeJSON serializes v as JSON with the correct content-type. Errors during
// encoding are logged but cannot be reported to the client — the status code
// has already been committed.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("rest: encode response", "err", err)
	}
}

func (h *RestHandler) create(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAdminBodyBytes)
	var body struct {
		Name string `json:"name"`
		// Raw, so that null is refused and not taken for a key without scopes.
		Scopes json.RawMessage `json:"scopes"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || body.Name == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	// A brace in the wrong place can put the scopes behind the object, and a key
	// made without them would have full access.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		http.Error(w, "bad request: something follows the JSON object", http.StatusBadRequest)
		return
	}
	var scopes *auth.Scopes
	if body.Scopes != nil {
		var err error
		if scopes, err = parseScopes(body.Scopes); err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
	}
	secret, err := auth.GenerateSecret()
	if err != nil {
		slog.Error("rest: generate secret", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	k, err := h.deps.Store.CreateScopedKey(r.Context(), body.Name, auth.HashSecret(secret), scopes)
	if err != nil {
		slog.Error("rest: create key", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	audit(r, slog.LevelInfo, "key.create", "key_id", k.ID, "name", sanitizeLogValue(k.Name))
	writeJSON(w, http.StatusCreated, map[string]string{"id": k.ID, "name": k.Name, "secret": secret})
}

// parseScopes reads the scopes of a new key. The error says what is wrong with
// them, for the caller to read.
func parseScopes(raw []byte) (*auth.Scopes, error) {
	s, err := auth.ParseScopes(raw)
	if err != nil {
		return nil, err
	}
	if len(s.ChannelPrefixes) > maxScopePrefixes {
		return nil, fmt.Errorf("channel_prefixes has more than %d prefixes", maxScopePrefixes)
	}
	// A prefix that no channel name can start with is a mistake as well.
	for i, p := range s.ChannelPrefixes {
		if err := conn.ValidateChannelName(p); err != nil {
			return nil, fmt.Errorf("channel_prefixes[%d]: %w", i, err)
		}
		if conn.ChannelReserved(p) {
			return nil, fmt.Errorf("channel_prefixes[%d] starts with _, which is reserved for server use", i)
		}
	}
	return s, nil
}

func (h *RestHandler) list(w http.ResponseWriter, r *http.Request) {
	keys, err := h.deps.Store.ListKeys(r.Context())
	if err != nil {
		slog.Error("rest: list keys", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	views := make([]keyView, len(keys))
	for i, k := range keys {
		views[i] = toKeyView(k)
	}
	writeJSON(w, http.StatusOK, views)
}

func (h *RestHandler) revoke(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := h.deps.Store.RevokeKey(r.Context(), id)
	if errors.Is(err, store.ErrKeyNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		slog.Error("rest: revoke key", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// The store change stops new upgrades, sign requests and publishes over
	// HTTP; sockets already open with the key would otherwise keep working until
	// they disconnect.
	n := h.deps.Hub.CloseKey(id, websocket.StatusPolicyViolation, "key revoked")
	audit(r, slog.LevelInfo, "key.revoke", "key_id", id, "connections_closed", n)
	w.WriteHeader(http.StatusNoContent)
}

// rotate gives a key a new secret. Only the app server has to know: browsers
// connect with the id, which stays, and no socket is closed.
func (h *RestHandler) rotate(w http.ResponseWriter, r *http.Request) {
	grace, err := rotateGrace(r.URL.RawQuery)
	if err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	// POST /v1/keys takes its options in the body, so that is where a grace can
	// end up by mistake. It must not get the default there either.
	if _, err := io.ReadFull(r.Body, make([]byte, 1)); !errors.Is(err, io.EOF) {
		http.Error(w, "bad request: a rotate takes no body: put grace in the query, as ?grace=<duration>", http.StatusBadRequest)
		return
	}
	secret, err := auth.GenerateSecret()
	if err != nil {
		slog.Error("rest: generate secret", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	var prevUntil *time.Time
	if grace > 0 {
		t := time.Now().Add(grace).UTC().Truncate(time.Millisecond) // all that SQLite keeps
		prevUntil = &t
	}
	k, err := h.deps.Store.RotateSecret(r.Context(), r.PathValue("id"), auth.HashSecret(secret), prevUntil)
	if errors.Is(err, store.ErrKeyNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if errors.Is(err, store.ErrKeyRevoked) {
		http.Error(w, "key is revoked", http.StatusConflict)
		return
	}
	if err != nil {
		slog.Error("rest: rotate key", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	audit(r, slog.LevelInfo, "key.rotate", "key_id", k.ID, "grace", grace.String())
	writeJSON(w, http.StatusCreated, struct {
		ID        string     `json:"id"`
		Name      string     `json:"name"`
		Secret    string     `json:"secret"`
		PrevUntil *time.Time `json:"previous_valid_until,omitempty"`
	}{k.ID, k.Name, secret, k.PrevExpiresAt})
}

// rotateGrace reads the query of a rotate. It refuses everything but one good
// grace, because somebody who wants a leaked secret gone at once must not get
// the default for a typo.
func rotateGrace(rawQuery string) (time.Duration, error) {
	query, err := url.ParseQuery(rawQuery)
	if err == nil && len(query) == 0 {
		return defaultRotateGrace, nil
	}
	if values := query["grace"]; err == nil && len(query) == 1 && len(values) == 1 {
		if grace, err := time.ParseDuration(values[0]); err == nil && grace >= 0 && grace <= maxRotateGrace {
			return grace, nil
		}
	}
	return 0, errors.New("the only parameter is grace, a duration from 0 to 720h such as 30m")
}

// previousValidUntil says until when the secret from before the last rotate
// works. It is nil if that secret does not work now.
func previousValidUntil(k store.Key) *time.Time {
	if k.RevokedAt != nil || k.PrevExpiresAt == nil || !time.Now().Before(*k.PrevExpiresAt) {
		return nil
	}
	return k.PrevExpiresAt
}

// checkSecret reports whether secret is one that works for k now.
func checkSecret(k store.Key, secret string) bool {
	if k.RevokedAt != nil {
		return false
	}
	return auth.VerifySecret(secret, k.SecretHash) ||
		previousValidUntil(k) != nil && auth.VerifySecret(secret, k.PrevSecretHash)
}

// authKey returns the API key whose id and secret r carries in its Authorization
// header. If it returns false, it has answered r.
func (h *RestHandler) authKey(w http.ResponseWriter, r *http.Request) (store.Key, bool) {
	ah := r.Header.Get("Authorization")
	creds := strings.TrimPrefix(ah, "Bearer ")
	parts := strings.SplitN(creds, ":", 2)
	if len(parts) != 2 {
		http.Error(w, "bad credentials", http.StatusUnauthorized)
		return store.Key{}, false
	}
	k, err := h.deps.Store.LookupKey(r.Context(), parts[0])
	if err != nil && !errors.Is(err, store.ErrKeyNotFound) {
		// A store that could not answer is not a verdict on the credentials;
		// see the same branch in UpgradeHandler.ServeHTTP.
		if r.Context().Err() == nil {
			slog.Error("rest: lookup key", "err", err)
		}
		http.Error(w, "key store unavailable", http.StatusServiceUnavailable)
		return store.Key{}, false
	}
	if err != nil || !checkSecret(k, parts[1]) {
		http.Error(w, "bad credentials", http.StatusUnauthorized)
		return store.Key{}, false
	}
	return k, true
}

// recheckKey checks the key of r again once its body is in. authKey comes before
// the body, so that only somebody who has a key can make the server read one. But
// whoever sends the request decides when its body arrives, and a key that was
// stopped by then must not be good for it any more. If it returns false, it has
// answered r.
//
// net/http ends the context of r when the sender hangs up, and the lookup goes on
// without it: an app server that does not wait for the answer still gets its event
// out.
func (h *RestHandler) recheckKey(w http.ResponseWriter, r *http.Request) bool {
	_, ok := h.authKey(w, r.WithContext(context.WithoutCancel(r.Context())))
	return ok
}

func (h *RestHandler) sign(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAdminBodyBytes)
	k, ok := h.authKey(w, r)
	if !ok {
		return
	}
	var body struct {
		SocketID string `json:"socket_id"`
		Channel  string `json:"channel"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if !h.recheckKey(w, r) {
		return
	}
	// Only mint tokens that a real subscribe could use. socket_id must be a
	// ULID, the only shape /v1/connect issues, which also keeps '|' and ':'
	// out of the MAC input (see auth.macPayload for the field-shift forgery
	// that closed). channel must pass the same rules the WS handler applies
	// and must actually require a token.
	if _, err := ulid.ParseStrict(body.SocketID); err != nil {
		http.Error(w, "bad request: socket_id is not a valid socket id", http.StatusBadRequest)
		return
	}
	if conn.ValidateChannelName(body.Channel) != nil || !conn.ChannelRequiresAuth(body.Channel) {
		http.Error(w, "bad request: channel must be a valid private- or presence- channel name", http.StatusBadRequest)
		return
	}
	// A key that may only listen can sign: a token lets a socket subscribe, and
	// what that socket may publish is up to the key it was opened with.
	if !k.Scopes.AllowsChannel(body.Channel) {
		http.Error(w, "this API key may not use this channel", http.StatusForbidden)
		return
	}
	tok, err := auth.SignToken(h.deps.SigningSecret, body.SocketID, body.Channel, time.Now().Add(5*time.Minute))
	if err != nil {
		slog.Error("rest: sign token", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": tok})
}

// publish sends one event for an app server that has no WebSocket open. The
// secret of a key can sign a token for every channel the key may use, so a
// private- or presence- channel asks for nothing more here. As on a socket, the
// rate limit comes last, so a request that another check refuses costs the key
// nothing.
func (h *RestHandler) publish(w http.ResponseWriter, r *http.Request) {
	if h.deps.Draining != nil && h.deps.Draining() {
		http.Error(w, "draining", http.StatusServiceUnavailable)
		return
	}
	k, ok := h.authKey(w, r)
	if !ok {
		return
	}
	// The body may be as long as a message on a socket.
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(h.deps.Limits.WithDefaults().MaxFrameBytes)))
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		http.Error(w, fmt.Sprintf("body exceeds %d bytes", tooBig.Limit), http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil {
		http.Error(w, "bad request: body could not be read", http.StatusBadRequest)
		return
	}
	if !h.recheckKey(w, r) {
		return
	}
	channel, data, err := parsePublish(raw)
	if err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if !k.Scopes.MayPublish() {
		http.Error(w, "this API key may not publish", http.StatusForbidden)
		return
	}
	if !k.Scopes.AllowsChannel(channel) {
		http.Error(w, "this API key may not use this channel", http.StatusForbidden)
		return
	}
	if !h.deps.RateLimit.Allow(k.ID) {
		metrics.RateLimited.WithLabelValues("key", "publish").Inc()
		// Every key gets at least one more request a second (--key-rate).
		w.Header().Set("Retry-After", "1")
		http.Error(w, "too many publishes for this API key", http.StatusTooManyRequests)
		return
	}
	// Lookup, not GetOrCreate. A channel that does not exist has nobody to send
	// to, and creating it would let one key fill the registry with names.
	ch, _ := h.deps.Registry.Lookup(channel)
	id := conn.Publish(r.Context(), h.deps.Fanout, ch, channel, data)
	writeJSON(w, http.StatusAccepted, map[string]string{"id": id})
}

// parsePublish reads the body of a publish. The error says what is wrong with
// it, for the caller to read.
func parsePublish(raw []byte) (channel string, data json.RawMessage, err error) {
	// encoding/json does not check this. (*conn.Conn).handle says what it would
	// do to the browsers on the channel.
	if !utf8.Valid(raw) {
		return "", nil, errors.New("body is not valid UTF-8")
	}
	var body struct {
		Channel string          `json:"channel"`
		Data    json.RawMessage `json:"data"`
	}
	malformed := errors.New("body must be a JSON object with only channel and data")
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		return "", nil, malformed
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) { // something follows the object
		return "", nil, malformed
	}
	if err := conn.ValidateChannelName(body.Channel); err != nil {
		return "", nil, err
	}
	if conn.ChannelReserved(body.Channel) {
		return "", nil, errors.New("channel name reserved for server use")
	}
	return body.Channel, body.Data, nil
}
