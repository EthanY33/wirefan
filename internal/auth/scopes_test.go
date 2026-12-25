package auth

import (
	"encoding/json"
	"testing"
)

func TestScopesAllow(t *testing.T) {
	no, yes := false, true
	for _, tc := range []struct {
		name       string
		scopes     *Scopes
		mayPublish bool
		allows     map[string]bool
	}{
		{"no scopes", nil, true, map[string]bool{"news": true, "private-room": true}},
		{"nothing set", &Scopes{}, true, map[string]bool{"news": true}},
		{"publish true", &Scopes{Publish: &yes}, true, map[string]bool{"news": true}},
		{"listen-only", &Scopes{Publish: &no}, false, map[string]bool{"news": true, "private-room": true}},
		{
			"prefixes",
			&Scopes{ChannelPrefixes: []string{"public-news-", "private-news-"}},
			true,
			map[string]bool{
				"public-news-eu":  true,
				"public-news-":    true,
				"private-news-eu": true,
				"public-news":     false,
				"public-newsroom": false,
				"Public-news-eu":  false,
				"x-public-news-":  false,
				"":                false,
			},
		},
		{"no prefix at all", &Scopes{ChannelPrefixes: []string{}}, true, map[string]bool{"news": false, "": false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.scopes.MayPublish(); got != tc.mayPublish {
				t.Errorf("MayPublish = %v, want %v", got, tc.mayPublish)
			}
			for channel, want := range tc.allows {
				if got := tc.scopes.AllowsChannel(channel); got != want {
					t.Errorf("AllowsChannel(%q) = %v, want %v", channel, got, want)
				}
			}
		})
	}
}

// TestEmptyPrefixListIsKept: ParseScopes refuses an empty list, so only a bug can
// make a key with one. Written to the key store it has to stay a list, so that
// reading the key is an error. Left out, it would allow every channel.
func TestEmptyPrefixListIsKept(t *testing.T) {
	no := false
	got, err := json.Marshal(&Scopes{Publish: &no, ChannelPrefixes: []string{}})
	if want := `{"publish":false,"channel_prefixes":[]}`; err != nil || string(got) != want {
		t.Errorf("got %s, %v, want %s", got, err, want)
	}
}

// TestParseScopes also proves that scopes survive being written as JSON, which
// is how the key store keeps them.
func TestParseScopes(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`{"publish":false}`, `{"publish":false}`},
		{`{"channel_prefixes":["a-","b-"]}`, `{"channel_prefixes":["a-","b-"]}`},
		{`{"channel_prefixes":["a-"],"publish":false}`, `{"publish":false,"channel_prefixes":["a-"]}`},
		{` { "publish" : true, "channel_prefixes" : [ "a-" ] } `, `{"publish":true,"channel_prefixes":["a-"]}`},
	} {
		s, err := ParseScopes([]byte(tc.in))
		if err != nil {
			t.Errorf("ParseScopes(%s): %v", tc.in, err)
			continue
		}
		got, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != tc.want {
			t.Errorf("ParseScopes(%s) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

// TestParseScopesRefuses holds everything that could be a limit somebody meant
// to set and did not. Reading any of it as "no limit" would hand out a key with
// more access than that.
func TestParseScopesRefuses(t *testing.T) {
	for _, in := range []string{
		``,
		`null`,
		`{}`,
		`{"publish":true}`,
		`{"publish":null}`,
		`{"publish":"false"}`,
		`{"publish":0}`,
		`{"publish":false,"channel_prefixes":null}`,
		`{"publish":null,"channel_prefixes":["a-"]}`,
		`{"channel_prefixes":[]}`,
		`{"publish":false,"channel_prefixes":[]}`,
		`{"channel_prefixes":[""]}`,
		`{"channel_prefixes":["a-",""]}`,
		`{"channel_prefixes":["a-",null]}`,
		`{"channel_prefixes":"a-"}`,
		`{"channel_prefixes":[1]}`,
		`{"publish":false,"subscribe":false}`,
		`{"publish":false,"channels":["a-"]}`,
		`{"publish":false} {}`,
		`{"publish":false`,
		`["publish"]`,
		`false`,
	} {
		if s, err := ParseScopes([]byte(in)); err == nil || s != nil {
			t.Errorf("ParseScopes(%s) = %+v, %v, want an error", in, s, err)
		}
	}
}
