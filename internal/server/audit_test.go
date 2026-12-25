package server

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/EthanY33/wirefan/internal/auth"
	"github.com/EthanY33/wirefan/internal/hub"
	"github.com/EthanY33/wirefan/internal/store"
	"github.com/coder/websocket"
)

const (
	auditAdminToken = "admin-token-5d1f0c"
	auditCaller     = "203.0.113.7:50312"
)

// keyConn is an open conn on one API key, for counting what a revoke closes.
type keyConn struct{ keyID string }

func (c *keyConn) APIKeyID() string                      { return c.keyID }
func (*keyConn) CloseFrame(websocket.StatusCode, string) {}
func (*keyConn) CloseNow()                               {}

// auditRig is the admin routes and everything they log. Lines are captured as
// JSON so a test can read their fields, and down to debug because no level may
// show a secret.
type auditRig struct {
	mux  *http.ServeMux
	hub  *hub.Hub
	logs *lockedBuffer
}

func newAuditRig(t *testing.T) auditRig {
	t.Helper()
	logs := captureLogs(t)
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	h := hub.New()
	mux := http.NewServeMux()
	NewRestHandler(RestDeps{Store: store.NewMemory(), AdminToken: auditAdminToken, SigningSecret: "server-signing-secret", Hub: h}).RegisterAdmin(mux)
	return auditRig{mux, h, logs}
}

// call sends one request from auditCaller, checks its status and returns the
// body. The X-Forwarded-For header is there to be ignored: the admin listener
// is not behind a proxy, so the caller wrote it.
func (a auditRig) call(t *testing.T, method, target, authz, body string, status int) []byte {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.RemoteAddr = auditCaller
	req.Header.Set("X-Forwarded-For", "198.51.100.9")
	if authz != "" {
		req.Header.Set("Authorization", authz)
	}
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	if rec.Code != status {
		t.Fatalf("%s %s: status %d, want %d", method, target, rec.Code, status)
	}
	return rec.Body.Bytes()
}

// lines returns the fields of every line logged so far, without the time.
func (a auditRig) lines(t *testing.T) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for dec := json.NewDecoder(strings.NewReader(a.logs.String())); dec.More(); {
		var line map[string]any
		if err := dec.Decode(&line); err != nil {
			t.Fatal(err)
		}
		delete(line, "time")
		lines = append(lines, line)
	}
	return lines
}

// TestAuditAdminEvents: creating, rotating or revoking an API key, the most
// sensitive thing this server does, writes exactly one line that says what
// happened and from which address, and so does a wrong admin token. Nothing
// logged may hold a secret, the admin token or what was presented in its place.
func TestAuditAdminEvents(t *testing.T) {
	a := newAuditRig(t)
	const good = "Bearer " + auditAdminToken

	var key struct{ ID, Secret string }
	created := a.call(t, "POST", "/v1/keys", good, `{"name":"app"}`, http.StatusCreated)
	if err := json.Unmarshal(created, &key); err != nil || key.ID == "" || key.Secret == "" {
		t.Fatalf("create answered %s (%v)", created, err)
	}
	rotated := a.call(t, "POST", "/v1/keys/"+key.ID+"/rotate", good, "", http.StatusCreated)
	var next struct{ Secret string }
	if err := json.Unmarshal(rotated, &next); err != nil || next.Secret == "" {
		t.Fatalf("rotate answered %s (%v)", rotated, err)
	}
	a.call(t, "POST", "/v1/keys/"+key.ID+"/rotate?grace=0", good, "", http.StatusCreated)
	for _, id := range []string{key.ID, key.ID, "some-other-key"} {
		if _, ok := a.hub.Add(&keyConn{id}); !ok {
			t.Fatal("hub refused a conn")
		}
	}
	a.call(t, "DELETE", "/v1/keys/"+key.ID, good, "", http.StatusNoContent)
	// These change nothing, so they are not events.
	a.call(t, "GET", "/v1/keys", good, "", http.StatusOK)
	a.call(t, "DELETE", "/v1/keys/no-such-key", good, "", http.StatusNotFound)
	a.call(t, "POST", "/v1/keys/no-such-key/rotate", good, "", http.StatusNotFound)
	a.call(t, "POST", "/v1/keys/"+key.ID+"/rotate", good, "", http.StatusConflict)
	// No token, a wrong one, and the wrong scheme.
	a.call(t, "GET", "/v1/keys", "", "", http.StatusUnauthorized)
	a.call(t, "POST", "/v1/keys", "Bearer presented-81c2e7", `{"name":"app"}`, http.StatusUnauthorized)
	a.call(t, "DELETE", "/v1/keys/"+key.ID, "Basic presented-77aa04", "", http.StatusUnauthorized)

	refused := func(method, path string) map[string]any {
		return map[string]any{"level": "WARN", "msg": "admin.auth_failed", "audit": true,
			"remote_addr": auditCaller, "method": method, "path": path}
	}
	want := []map[string]any{
		{"level": "INFO", "msg": "key.create", "audit": true,
			"remote_addr": auditCaller, "key_id": key.ID, "name": "app"},
		{"level": "INFO", "msg": "key.rotate", "audit": true,
			"remote_addr": auditCaller, "key_id": key.ID, "grace": "24h0m0s"},
		{"level": "INFO", "msg": "key.rotate", "audit": true,
			"remote_addr": auditCaller, "key_id": key.ID, "grace": "0s"},
		{"level": "INFO", "msg": "key.revoke", "audit": true,
			"remote_addr": auditCaller, "key_id": key.ID, "connections_closed": 2.0},
		refused("GET", "/v1/keys"),
		refused("POST", "/v1/keys"),
		refused("DELETE", "/v1/keys/"+key.ID),
	}
	if got := a.lines(t); !reflect.DeepEqual(got, want) {
		t.Errorf("logged:\n%v\nwant:\n%v", got, want)
	}

	for what, secret := range map[string]string{
		"the key secret":              key.Secret,
		"the key secret's hash":       auth.HashSecret(key.Secret),
		"the second secret":           next.Secret,
		"the second secret's hash":    auth.HashSecret(next.Secret),
		"the admin token":             auditAdminToken,
		"the presented bearer token":  "presented-81c2e7",
		"the presented basic secret":  "presented-77aa04",
		"the X-Forwarded-For address": "198.51.100.9",
	} {
		if strings.Contains(a.logs.String(), secret) {
			t.Errorf("%s is in the log: %s", what, a.logs.String())
		}
	}
}

// TestAuditBoundsCallerText: the key name and the path of a refused request
// are the caller's own words, and the path needs no token at all. Neither may
// put a control character or a noncharacter in the log or grow a line past
// sanitizeLogValue's 1 KiB. A line break could forge a line. U+0085 stands for
// the control characters from U+0080 on, and U+FDD0 and U+FFFE stand for the
// noncharacters. Go writes all of those into JSON as they are, and journalctl
// then shows "[... blob data]" in place of the line.
func TestAuditBoundsCallerText(t *testing.T) {
	long := strings.Repeat("x", 4096)
	for _, char := range []string{"\n", "\u0085", "\ufdd0", "\ufffe"} {
		t.Run(fmt.Sprintf("%+q", char), func(t *testing.T) {
			a := newAuditRig(t)
			name, err := json.Marshal("a" + char + "b" + long)
			if err != nil {
				t.Fatal(err)
			}
			a.call(t, "POST", "/v1/keys", "Bearer "+auditAdminToken, `{"name":`+string(name)+`}`, http.StatusCreated)
			a.call(t, "DELETE", "/v1/keys/a"+url.PathEscape(char)+"b"+long, "", "", http.StatusUnauthorized)

			lines := a.lines(t)
			if len(lines) != 2 {
				t.Fatalf("%d log lines, want 2: %v", len(lines), lines)
			}
			// The text is cut first, and then the character becomes one byte.
			want := 1024 - len(char) + 1
			for i, c := range []struct{ field, prefix string }{{"name", "a?bxxx"}, {"path", "/v1/keys/a?bxxx"}} {
				got, _ := lines[i][c.field].(string)
				if !strings.HasPrefix(got, c.prefix) || len(got) != want {
					t.Errorf("%s is %d bytes, %.20q...; want %d bytes starting with %q", c.field, len(got), got, want, c.prefix)
				}
			}
		})
	}
}
