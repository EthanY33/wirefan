package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/EthanY33/wirefan/internal/auth"
	"github.com/EthanY33/wirefan/internal/store"
)

// rotated is the answer to a rotate.
type rotated struct {
	ID, Name, Secret string
	PrevUntil        *time.Time `json:"previous_valid_until"`
}

// rotate gives the key id, which is called "app", a new secret over the admin
// API. query is a string such as "?grace=0", or empty.
func (r *publishRig) rotate(t *testing.T, id, query string) rotated {
	t.Helper()
	status, text := r.admin("POST", "/v1/keys/"+id+"/rotate"+query, "")
	var got rotated
	if err := json.Unmarshal([]byte(text), &got); err != nil || status != http.StatusCreated ||
		got.ID != id || got.Name != "app" || got.Secret == "" {
		t.Fatalf("rotate%s: got %d %s, want 201 with the id, the name and a new secret", query, status, text)
	}
	return got
}

// checkSecrets fails t unless an app server can sign and publish as the key id
// with each secret in good, and do neither with one in bad.
func (r *publishRig) checkSecrets(t *testing.T, id string, good, bad []string) {
	t.Helper()
	check := func(name string, secrets []string, sign, publish int) {
		for i, secret := range secrets {
			signed, _ := serve(r.s.mux, "POST", "/v1/auth/sign", id+":"+secret, `{"channel":"private-room","socket_id":"`+testSocketID+`"}`)
			published, _ := serve(r.s.mux, "POST", "/v1/publish", id+":"+secret, `{"channel":"public-room"}`)
			if signed != sign || published != publish {
				t.Errorf("%s secret %d: sign answered %d and publish %d, want %d and %d", name, i, signed, published, sign, publish)
			}
		}
	}
	check("working", good, http.StatusOK, http.StatusAccepted)
	check("old", bad, http.StatusUnauthorized, http.StatusUnauthorized)
}

// listedPrevUntil is the previous_valid_until that GET /v1/keys shows for the
// key id, or empty.
func (r *publishRig) listedPrevUntil(t *testing.T, id string) string {
	t.Helper()
	_, text := r.admin("GET", "/v1/keys", "")
	var keys []map[string]any
	if err := json.Unmarshal([]byte(text), &keys); err != nil {
		t.Fatalf("list: %s: %v", text, err)
	}
	for _, k := range keys {
		if k["id"] == id {
			until, _ := k["previous_valid_until"].(string)
			return until
		}
	}
	t.Fatalf("key %s is not in the list: %s", id, text)
	return ""
}

// TestRotateOverlap: after a rotate the old secret works next to the new one, for
// a day unless the caller says otherwise. No more than two work at once, and
// with a grace of 0 only the new one does.
func TestRotateOverlap(t *testing.T) {
	r := newPublishRig(t, nil)
	id, first := r.createKey(t, `{"name":"app"}`)
	secrets := []string{first}
	for _, tc := range []struct {
		query string
		grace time.Duration
	}{
		{"", 24 * time.Hour},
		{"?grace=720h", 720 * time.Hour},
		{"?grace=1h30m", 90 * time.Minute},
	} {
		before := time.Now().Truncate(time.Millisecond)
		got := r.rotate(t, id, tc.query)
		after := time.Now()
		if got.PrevUntil == nil || got.PrevUntil.Before(before.Add(tc.grace)) || got.PrevUntil.After(after.Add(tc.grace)) {
			t.Errorf("rotate%s: previous_valid_until is %v, want %v after now", tc.query, got.PrevUntil, tc.grace)
		} else if listed, want := r.listedPrevUntil(t, id), got.PrevUntil.Format(time.RFC3339Nano); listed != want {
			t.Errorf("rotate%s: the list shows previous_valid_until %q, want %q", tc.query, listed, want)
		}
		secrets = append(secrets, got.Secret)
		n := len(secrets)
		r.checkSecrets(t, id, secrets[n-2:], secrets[:n-2])
	}

	got := r.rotate(t, id, "?grace=0")
	if got.PrevUntil != nil {
		t.Errorf("rotate?grace=0: previous_valid_until is %v, want none", got.PrevUntil)
	}
	r.checkSecrets(t, id, []string{got.Secret}, secrets)
	if listed := r.listedPrevUntil(t, id); listed != "" {
		t.Errorf("after ?grace=0 the list shows previous_valid_until %q, want none", listed)
	}
}

// TestRotateOverlapEnds: once the time is up, only the new secret works and the
// list no longer says otherwise.
func TestRotateOverlapEnds(t *testing.T) {
	r := newPublishRig(t, nil)
	id, first := r.createKey(t, `{"name":"app"}`)
	got := r.rotate(t, id, "?grace=2ms")
	if got.PrevUntil == nil {
		t.Fatal("no previous_valid_until")
	}
	for !time.Now().After(*got.PrevUntil) {
		time.Sleep(time.Millisecond)
	}
	r.checkSecrets(t, id, []string{got.Secret}, []string{first})
	if listed := r.listedPrevUntil(t, id); listed != "" {
		t.Errorf("the list shows previous_valid_until %q after it has passed, want none", listed)
	}
}

// TestRotateThenRevoke: a revoke stops both secrets, however much time the old
// one had left, and the key cannot get another one.
func TestRotateThenRevoke(t *testing.T) {
	r := newPublishRig(t, nil)
	id, first := r.createKey(t, `{"name":"app"}`)
	second := r.rotate(t, id, "").Secret
	if status, text := r.admin("DELETE", "/v1/keys/"+id, ""); status != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", status, text)
	}
	r.checkSecrets(t, id, nil, []string{first, second})
	if listed := r.listedPrevUntil(t, id); listed != "" {
		t.Errorf("the list shows previous_valid_until %q for a revoked key, want none", listed)
	}
	for _, query := range []string{"", "?grace=0"} {
		if status, text := r.admin("POST", "/v1/keys/"+id+"/rotate"+query, ""); status != http.StatusConflict || text != "key is revoked" {
			t.Errorf("rotate%s of a revoked key: got %d %q, want 409 \"key is revoked\"", query, status, text)
		}
	}
	r.checkSecrets(t, id, nil, []string{first, second})
}

// TestRotateRefusals: a rotate that is refused changes nothing. That goes for
// every mistake in the query and for a grace in the body as well, because somebody
// who wants a leaked secret gone at once must not get the default of a day for a
// slip.
func TestRotateRefusals(t *testing.T) {
	r := newPublishRig(t, nil)
	id, secret := r.createKey(t, `{"name":"app"}`)
	target := "/v1/keys/" + id + "/rotate"

	for _, query := range []string{
		"?grace=-1h", "?grace=abc", "?grace=721h", "?grace=720h0m0.001s", "?grace=24", "?grace=", "?grace",
		"?grace=%zz", "?grace=0&%zz", "?grace=0;x=1", "?grace=0&grace=24h", "?grace=0&x=1", "?Grace=0", "?garce=0",
	} {
		const want = "bad request: the only parameter is grace, a duration from 0 to 720h such as 30m"
		if status, text := r.admin("POST", target+query, ""); status != http.StatusBadRequest || text != want {
			t.Errorf("rotate%s: got %d %q, want 400 %q", query, status, text, want)
		}
	}
	for _, body := range []string{"grace=0", `{"grace":"0"}`, "{}"} {
		const want = "bad request: a rotate takes no body: put grace in the query, as ?grace=<duration>"
		for _, query := range []string{"", "?grace=0"} {
			if status, text := r.admin("POST", target+query, body); status != http.StatusBadRequest || text != want {
				t.Errorf("rotate%s with body %s: got %d %q, want 400 %q", query, body, status, text, want)
			}
		}
	}
	if status, text := r.admin("POST", "/v1/keys/01J8Z4Q0M3W6B9XKAV5T2C7RPD/rotate", ""); status != http.StatusNotFound || text != "not found" {
		t.Errorf("unknown key: got %d %q, want 404 \"not found\"", status, text)
	}
	for _, bearer := range []string{"", "wrong", id + ":" + secret} {
		if status, _ := serve(r.s.adminMux, "POST", target, bearer, ""); status != http.StatusUnauthorized {
			t.Errorf("rotate with bearer token %q: got %d, want 401", bearer, status)
		}
	}

	r.checkSecrets(t, id, []string{secret}, nil)
	if listed := r.listedPrevUntil(t, id); listed != "" {
		t.Errorf("a refused rotate left previous_valid_until %q", listed)
	}
}

// failingRotateStore is a Store that cannot save a new secret.
type failingRotateStore struct{ store.Store }

func (failingRotateStore) RotateSecret(context.Context, string, string, *time.Time) (store.Key, error) {
	return store.Key{}, errors.New("disk full")
}

// TestRotateStoreFailure: a secret that could not be saved is not handed out.
func TestRotateStoreFailure(t *testing.T) {
	logs := captureLogs(t)
	r := newPublishRig(t, func(d *Deps) { d.Store = failingRotateStore{d.Store} })
	id, secret := r.createKey(t, `{"name":"app"}`)
	if status, text := r.admin("POST", "/v1/keys/"+id+"/rotate", ""); status != http.StatusInternalServerError || text != "internal error" {
		t.Errorf("got %d %q, want 500 \"internal error\"", status, text)
	}
	if out := logs.String(); !strings.Contains(out, "disk full") || strings.Contains(out, "key.rotate") {
		t.Errorf("the log should hold the failure and no key.rotate event: %s", out)
	}
	r.checkSecrets(t, id, []string{secret}, nil)
}

// TestRotateDisconnectsNobody: a rotate concerns the app server alone. A socket
// that is open on the key stays open, and a token that was signed with the old
// secret still works, even if that secret stopped at once.
func TestRotateDisconnectsNobody(t *testing.T) {
	r := newPublishRig(t, nil)
	id, first := r.createKey(t, `{"name":"app"}`)
	r.keyID = id
	c, socketID := r.connect(t)
	status, text := serve(r.s.mux, "POST", "/v1/auth/sign", id+":"+first, `{"channel":"private-room","socket_id":"`+socketID+`"}`)
	var signed struct{ Token string }
	if err := json.Unmarshal([]byte(text), &signed); err != nil || status != http.StatusOK {
		t.Fatalf("sign: got %d %s, want 200 with a token", status, text)
	}

	r.creds = id + ":" + r.rotate(t, id, "?grace=0").Secret

	if err := request(c, `{"type":"subscribe","channel":"private-room","token":"`+signed.Token+`"}`); err != nil {
		t.Fatal(err)
	}
	if got := nextFrame(t, c); got.Type != "subscribed" {
		t.Fatalf("subscribe with a token from before the rotate: got %s, want an ack", got.raw)
	}
	event := r.publish(t, `{"channel":"private-room","data":1}`)
	if got := nextFrame(t, c); got.ID != event {
		t.Errorf("the open socket got %s, want event %s", got.raw, event)
	}
}

// TestRotateHidesSecrets: the answer to a rotate is the only place a secret is
// ever shown. Neither it nor its hash is in the log or in the list of keys.
func TestRotateHidesSecrets(t *testing.T) {
	logs := captureLogs(t)
	r := newPublishRig(t, nil)
	id, first := r.createKey(t, `{"name":"app"}`)
	second := r.rotate(t, id, "").Secret
	r.checkSecrets(t, id, []string{first, second}, []string{"wrong"})

	_, list := r.admin("GET", "/v1/keys", "")
	if !strings.Contains(list, "previous_valid_until") || strings.Contains(strings.ToLower(list), "secret") {
		t.Errorf("the list should show previous_valid_until and nothing called secret: %s", list)
	}
	if !strings.Contains(logs.String(), "key.rotate") {
		t.Errorf("the rotate is not in the log: %s", logs.String())
	}
	for where, text := range map[string]string{"the log": logs.String(), "the list": list} {
		for _, secret := range []string{first, second} {
			if strings.Contains(text, secret) || strings.Contains(text, auth.HashSecret(secret)) {
				t.Errorf("%s holds a secret or its hash: %s", where, text)
			}
		}
	}
}
