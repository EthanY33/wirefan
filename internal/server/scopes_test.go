package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"
)

// admin sends a request to the admin listener and returns the answer.
func (r *publishRig) admin(method, target, body string) (status int, text string) {
	return serve(r.s.adminMux, method, target, r.deps.AdminToken, body)
}

// serve hands mux a request with a bearer token and returns the answer.
func serve(mux *http.ServeMux, method, target, bearer, body string) (status int, text string) {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

// createKey makes a key over the admin API.
func (r *publishRig) createKey(t *testing.T, body string) (id, secret string) {
	t.Helper()
	status, text := r.admin("POST", "/v1/keys", body)
	var key struct{ ID, Secret string }
	if err := json.Unmarshal([]byte(text), &key); err != nil || status != http.StatusCreated || key.ID == "" || key.Secret == "" {
		t.Fatalf("creating a key with %s: got %d %s, want 201 with an id and a secret", body, status, text)
	}
	return key.ID, key.Secret
}

// forbidden is the error frame for a request that the key's scopes do not allow.
func forbidden(message, op, channel string) string {
	return fmt.Sprintf(`{"type":"error","code":"FORBIDDEN_SCOPE","message":"%s","op":"%s","channel":"%s"}`, message, op, channel)
}

// TestListenOnlyKey: a page whose key may only listen gets every event and can
// send none to the others. Like the next test it goes from the admin API to a
// socket on a server made by New, because a limit that is lost on the way leaves
// the key with full access.
func TestListenOnlyKey(t *testing.T) {
	r := newPublishRig(t, nil)
	r.keyID, _ = r.createKey(t, `{"name":"page","scopes":{"publish":false}}`)
	page, other := r.subscribe(t, "public-room", "private-room"), r.subscribe(t, "public-room", "private-room")

	for _, channel := range []string{"public-room", "private-room"} {
		if err := request(page, `{"type":"publish","channel":"`+channel+`","data":"forged"}`); err != nil {
			t.Fatal(err)
		}
		if got, want := nextFrame(t, page).raw, forbidden("this API key may not publish", "publish", channel); got != want {
			t.Errorf("publish from the page:\ngot  %s\nwant %s", got, want)
		}
		// A socket gets its events in the order they were published, so a forged
		// one would come before this one.
		id := r.publish(t, `{"channel":"`+channel+`","data":"real"}`)
		for _, c := range []*websocket.Conn{page, other} {
			if got := nextFrame(t, c); got.ID != id {
				t.Errorf("a subscriber got %s, want event %s from the app server", got.raw, id)
			}
		}
	}
}

// TestKeyLimitedToPrefixes: a key for some channels works on those, and on the
// stats channel, and on no other.
func TestKeyLimitedToPrefixes(t *testing.T) {
	r := newPublishRig(t, nil)
	r.keyID, _ = r.createKey(t, `{"name":"news","scopes":{"channel_prefixes":["public-news-","private-news-"]}}`)
	c := r.subscribe(t, "public-news-eu", "private-news-eu", "_wirefan-stats")

	for _, channel := range []string{"public-room", "public-newsletter", "private-room"} {
		for _, op := range []string{"subscribe", "publish"} {
			if err := request(c, `{"type":"`+op+`","channel":"`+channel+`"}`); err != nil {
				t.Fatal(err)
			}
			if got, want := nextFrame(t, c).raw, forbidden("this API key may not use this channel", op, channel); got != want {
				t.Errorf("%s:\ngot  %s\nwant %s", op, got, want)
			}
		}
	}
	if err := request(c, `{"type":"publish","channel":"public-news-eu","data":1}`); err != nil {
		t.Fatal(err)
	}
	if got := nextFrame(t, c); got.Type != "event" {
		t.Errorf("publish inside the prefixes: got %s, want an event", got.raw)
	}
}

// TestScopesOverHTTP: the two requests an app server makes with the secret of a
// key are held to its scopes. A token only lets a socket listen, so a listen-only
// key may sign one. What is wrong with the credentials or the request is still
// answered first, and a publish that is forbidden costs the key nothing.
func TestScopesOverHTTP(t *testing.T) {
	r := newPublishRig(t, func(d *Deps) { d.RateLimit = budget(t, 1) })
	key := func(scopes string) string {
		id, secret := r.createKey(t, `{"name":"n"`+scopes+`}`)
		return id + ":" + secret
	}
	full := key(``)
	listenOnly := key(`,"scopes":{"publish":false}`)
	news := key(`,"scopes":{"channel_prefixes":["public-news-","private-news-"]}`)
	newsID, _, _ := strings.Cut(news, ":")

	const (
		noPublish = "this API key may not publish"
		noChannel = "this API key may not use this channel"
	)
	for _, tc := range []struct {
		name, path, creds, channel string
		status                     int
		text                       string // checked for a refusal
	}{
		{"full key signs", "/v1/auth/sign", full, "private-room", 200, ""},
		{"listen-only key signs", "/v1/auth/sign", listenOnly, "private-room", 200, ""},
		{"sign inside", "/v1/auth/sign", news, "private-news-eu", 200, ""},
		{"sign outside", "/v1/auth/sign", news, "private-room", 403, noChannel},
		{"sign outside with a wrong secret", "/v1/auth/sign", newsID + ":wrong", "private-room", 401, "bad credentials"},
		{"sign for a public channel outside", "/v1/auth/sign", news, "public-room", 400,
			"bad request: channel must be a valid private- or presence- channel name"},

		// Each key has one publish to spend, so a refusal that took it would show in
		// the publish after it.
		{"publish outside", "/v1/publish", news, "public-room", 403, noChannel},
		{"publish outside with a wrong secret", "/v1/publish", newsID + ":wrong", "public-room", 401, "bad credentials"},
		{"publish to the stats channel", "/v1/publish", news, "_wirefan-stats", 400, "bad request: channel name reserved for server use"},
		{"publish inside", "/v1/publish", news, "public-news-eu", 202, ""},
		{"publish outside with nothing left", "/v1/publish", news, "public-room", 403, noChannel},
		{"publish inside with nothing left", "/v1/publish", news, "public-news-eu", 429, "too many publishes for this API key"},
		{"publish with a listen-only key", "/v1/publish", listenOnly, "public-room", 403, noPublish},
		{"publish with a full key", "/v1/publish", full, "public-room", 202, ""},
	} {
		body := `{"channel":"` + tc.channel + `"}`
		if tc.path == "/v1/auth/sign" {
			body = `{"channel":"` + tc.channel + `","socket_id":"` + testSocketID + `"}`
		}
		status, text := serve(r.s.mux, "POST", tc.path, tc.creds, body)
		if status != tc.status || (tc.text != "" && text != tc.text) {
			t.Errorf("%s: got %d %q, want %d %q", tc.name, status, text, tc.status, tc.text)
		}
	}
}

// TestCreateKeyWithScopes: the answer to a create is the same with scopes and
// without, and the list shows them on the keys that have some.
func TestCreateKeyWithScopes(t *testing.T) {
	r := newPublishRig(t, nil)
	most := strings.Repeat(`"a-",`, 31) + `"` + strings.Repeat("b", 128) + `"`
	want := map[string]string{"app": "", "browsers": ""} // the keys of the rig
	for name, scopes := range map[string]string{
		"listen-only":   `{"publish":false}`,
		"some channels": `{"channel_prefixes":["public-news-","private-"]}`,
		"both":          `{"publish":false,"channel_prefixes":["public-news-"]}`,
		"most prefixes": `{"channel_prefixes":[` + most + `]}`,
		"full access":   ``,
	} {
		body := `{"name":"` + name + `"}`
		if scopes != "" {
			body = `{"name":"` + name + `","scopes":` + scopes + `}`
		}
		status, text := r.admin("POST", "/v1/keys", body)
		var created map[string]string
		if err := json.Unmarshal([]byte(text), &created); err != nil || status != http.StatusCreated ||
			len(created) != 3 || created["id"] == "" || created["name"] != name || created["secret"] == "" {
			t.Errorf("create %s: got %d %s, want 201 with only id, name and secret", name, status, text)
		}
		want[name] = scopes
	}

	status, text := r.admin("GET", "/v1/keys", "")
	var keys []struct {
		Name   string
		Scopes json.RawMessage
	}
	if err := json.Unmarshal([]byte(text), &keys); err != nil || status != http.StatusOK || len(keys) != len(want) {
		t.Fatalf("list: got %d %s, want 200 with %d keys", status, text, len(want))
	}
	for _, k := range keys {
		if string(k.Scopes) != want[k.Name] {
			t.Errorf("key %q is listed with scopes %s, want %s", k.Name, k.Scopes, want[k.Name])
		}
	}
}

// TestCreateKeyRefusesScopes: scopes the server cannot enforce to the letter are
// refused and no key is made. The answer says what to change.
func TestCreateKeyRefusesScopes(t *testing.T) {
	r := newPublishRig(t, nil)
	const (
		malformed = "scopes must be an object with publish (true or false), channel_prefixes (a list of strings) or both"
		noLimit   = "scopes limits nothing: set publish to false, list channel_prefixes, or leave scopes out for a key with full access"
		empty     = "channel_prefixes is empty: list at least one prefix, or leave it out to allow every channel"
	)
	for _, tc := range []struct{ scopes, text string }{
		{`"publish"`, malformed},
		{`{"publish":false,"subscribe":true}`, malformed},
		{`{"publish":false,"channel_prefixes":null}`, malformed},
		{`null`, noLimit},
		{`{}`, noLimit},
		{`{"publish":true}`, noLimit},
		{`{"channel_prefixes":[]}`, empty},
		{`{"publish":false,"channel_prefixes":[]}`, empty},
		{`{"channel_prefixes":["a-",""]}`, "channel_prefixes holds an empty prefix, which every channel name starts with"},
		{`{"channel_prefixes":["a-","_wirefan-"]}`, "channel_prefixes[1] starts with _, which is reserved for server use"},
		{`{"channel_prefixes":["a\u0001"]}`, "channel_prefixes[0]: channel name contains control character"},
		{`{"channel_prefixes":["` + strings.Repeat("a", 129) + `"]}`, "channel_prefixes[0]: channel name exceeds 128 bytes"},
		{`{"channel_prefixes":[` + strings.Repeat(`"a-",`, 32) + `"a-"]}`, "channel_prefixes has more than 32 prefixes"},
	} {
		status, text := r.admin("POST", "/v1/keys", `{"name":"n","scopes":`+tc.scopes+`}`)
		if want := "bad request: " + tc.text; status != http.StatusBadRequest || text != want {
			t.Errorf("scopes %.60s: got %d %q, want 400 %q", tc.scopes, status, text, want)
		}
	}
	// A brace in the wrong place puts the scopes behind the object. If they were
	// ignored there, the key would have full access.
	for _, rest := range []string{`,"scopes":{"publish":false}}`, ` {"scopes":{"publish":false}}`, `}`, `x`} {
		status, text := r.admin("POST", "/v1/keys", `{"name":"n"}`+rest)
		if want := "bad request: something follows the JSON object"; status != http.StatusBadRequest || text != want {
			t.Errorf("%s after the object: got %d %q, want 400 %q", rest, status, text, want)
		}
	}
	if _, text := r.admin("GET", "/v1/keys", ""); strings.Count(text, `"id"`) != 2 { // those of the rig
		t.Errorf("a refused request made a key: %s", text)
	}
	r.createKey(t, `{"name":"n"}`+" \r\n") // as from a file
}
