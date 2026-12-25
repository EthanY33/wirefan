package server

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/EthanY33/wirefan/internal/auth"
	"github.com/EthanY33/wirefan/internal/conn"
	"github.com/EthanY33/wirefan/internal/hub"
	"github.com/EthanY33/wirefan/internal/store"
	"github.com/coder/websocket"
	"github.com/oklog/ulid/v2"
)

// maxAdminBodyBytes caps inbound JSON for admin POST handlers. The admin
// surface only takes `{"name": "..."}`-shaped payloads, so 64 KiB is two
// orders of magnitude above legitimate use and well below the heap pressure
// an attacker could induce by spamming /v1/keys with multi-MB bodies.
const maxAdminBodyBytes = 1 << 16

type RestHandler struct {
	store         store.Store
	adminToken    string
	signingSecret string
	hub           *hub.Hub
}

// NewRestHandler wires the REST endpoints. h is the Hub tracking live
// WebSocket conns; revoking a key closes the conns opened with it.
func NewRestHandler(s store.Store, adminToken, signingSecret string, h *hub.Hub) *RestHandler {
	return &RestHandler{store: s, adminToken: adminToken, signingSecret: signingSecret, hub: h}
}

// keyView is the public projection of store.Key returned by GET /v1/keys.
// Crucially it omits SecretHash. The hash is unsalted SHA-256 over a
// 256-bit random secret, which is the right construction here: the input
// is full-entropy random rather than a human password, so there is nothing
// for a dictionary attack to exploit. The hash is still server-internal
// and has no business appearing in an admin list response.
type keyView struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	CreatedAt time.Time  `json:"created_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

func toKeyView(k store.Key) keyView {
	return keyView{ID: k.ID, Name: k.Name, CreatedAt: k.CreatedAt, RevokedAt: k.RevokedAt}
}

// Register mounts both public and admin endpoints on a single mux. Kept
// for callers that don't separate the two listeners.
func (h *RestHandler) Register(mux *http.ServeMux) {
	h.RegisterPublic(mux)
	h.RegisterAdmin(mux)
}

// RegisterPublic mounts endpoints reachable on the public listener. Today
// only /v1/auth/sign — it does its own credential check internally.
func (h *RestHandler) RegisterPublic(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/auth/sign", h.sign)
}

// RegisterAdmin mounts admin-only endpoints. The handlers gate themselves
// with requireAdmin, but operators should additionally bind these on a
// separate non-public listener (--admin-addr) so a misconfigured ingress
// can't expose them by accident.
func (h *RestHandler) RegisterAdmin(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/keys", h.requireAdmin(h.create))
	mux.HandleFunc("GET /v1/keys", h.requireAdmin(h.list))
	mux.HandleFunc("DELETE /v1/keys/{id}", h.requireAdmin(h.revoke))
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
		want := []byte(h.adminToken)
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
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || body.Name == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	secret, err := auth.GenerateSecret()
	if err != nil {
		slog.Error("rest: generate secret", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	k, err := h.store.CreateKey(r.Context(), body.Name, auth.HashSecret(secret))
	if err != nil {
		slog.Error("rest: create key", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	audit(r, slog.LevelInfo, "key.create", "key_id", k.ID, "name", sanitizeLogValue(k.Name))
	writeJSON(w, http.StatusCreated, map[string]string{"id": k.ID, "name": k.Name, "secret": secret})
}

func (h *RestHandler) list(w http.ResponseWriter, r *http.Request) {
	keys, err := h.store.ListKeys(r.Context())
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
	err := h.store.RevokeKey(r.Context(), id)
	if errors.Is(err, store.ErrKeyNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		slog.Error("rest: revoke key", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// The store change stops new upgrades and sign requests; sockets already
	// open with the key would otherwise keep working until they disconnect.
	n := h.hub.CloseKey(id, websocket.StatusPolicyViolation, "key revoked")
	audit(r, slog.LevelInfo, "key.revoke", "key_id", id, "connections_closed", n)
	w.WriteHeader(http.StatusNoContent)
}

func (h *RestHandler) sign(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAdminBodyBytes)
	ah := r.Header.Get("Authorization")
	creds := strings.TrimPrefix(ah, "Bearer ")
	parts := strings.SplitN(creds, ":", 2)
	if len(parts) != 2 {
		http.Error(w, "bad credentials", http.StatusUnauthorized)
		return
	}
	k, err := h.store.LookupKey(r.Context(), parts[0])
	if err != nil && !errors.Is(err, store.ErrKeyNotFound) {
		// A store that could not answer is not a verdict on the credentials;
		// see the same branch in UpgradeHandler.ServeHTTP.
		if r.Context().Err() == nil {
			slog.Error("rest: lookup key", "err", err)
		}
		http.Error(w, "key store unavailable", http.StatusServiceUnavailable)
		return
	}
	if err != nil || k.RevokedAt != nil || !auth.VerifySecret(parts[1], k.SecretHash) {
		http.Error(w, "bad credentials", http.StatusUnauthorized)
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
	tok, err := auth.SignToken(h.signingSecret, body.SocketID, body.Channel, time.Now().Add(5*time.Minute))
	if err != nil {
		slog.Error("rest: sign token", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": tok})
}
