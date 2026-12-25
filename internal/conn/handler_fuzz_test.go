package conn

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/EthanY33/wirefan/internal/auth"
	"github.com/EthanY33/wirefan/internal/fanout"
	"github.com/EthanY33/wirefan/internal/ratelimit"
	"github.com/EthanY33/wirefan/internal/registry"
	"golang.org/x/time/rate"
)

// FuzzHandle hands one arbitrary client message to a conn subscribed to
// "fuzz" and checks every frame that comes back (checkOutbound), once for a key
// with full access and once for one that may only listen, to channels whose name
// starts with "fuzz". handle runs on readPump's goroutine and nothing recovers
// there, so a message that made it panic would take down the whole server, and
// anyone with an API key can send one.
//
// go test runs the seeds below. CONTRIBUTING.md says how to search for other
// inputs and what to do with one that fails.
func FuzzHandle(f *testing.F) {
	subscribe := func(name string) string {
		return `{"type":"subscribe","channel":"` + name + `"}`
	}
	publish := func(data string) string {
		return `{"type":"publish","channel":"fuzz","data":` + data + `}`
	}
	publishRef := func(ref string) string {
		return `{"type":"publish","channel":"fuzz","data":1,"ref":` + ref + `}`
	}
	for _, seed := range []string{
		// The client frames shown in docs/PROTOCOL.md.
		`{
  "type": "subscribe",
  "channel": "private-room42",
  "token": "1714932000000:9f8a...c41d:VXNl...c2lnbg"
}`,
		`{ "type": "unsubscribe", "channel": "private-room42" }`,
		`{
  "type": "publish",
  "channel": "private-room42",
  "data": { "msg": "hello", "from": "alice" },
  "ref": "p-17"
}`,

		// Channels that need a token: none, junk, and one that is well formed
		// up to its signature.
		subscribe("private-x"),
		subscribe("presence-x"),
		`{"type":"subscribe","channel":"private-x","token":"junk"}`,
		`{"type":"subscribe","channel":"presence-x","token":"4102444800000:0123456789abcdef0123456789abcdef:` + strings.Repeat("A", 43) + `"}`,

		// Reserved names, and the one a client may subscribe to.
		subscribe("_internal"),
		subscribe("_wirefan-stats"),
		`{"type":"publish","channel":"_wirefan-stats","data":1}`,

		// Names on either side of what the listen-only key may use.
		subscribe("fuzz-2"),
		subscribe("Fuzz"),
		subscribe("fuz"),
		`{"type":"publish","channel":"fuz","data":1}`,

		// Names at the length limit, past it, and long enough that echoing one
		// would pass 1 KiB. The last is the longest that an error echoes: 128
		// characters that each take six bytes in JSON.
		subscribe(strings.Repeat("a", 128)),
		subscribe(strings.Repeat("a", 129)),
		subscribe(strings.Repeat("a", 2000)),
		subscribe(`bad\u0001name`),
		`{"type":"unsubscribe","channel":"` + strings.Repeat(`\u0001`, 128) + `"}`,

		// Publishes that come back as events.
		`{"type":"publish","channel":"fuzz"}`,
		publish(`null`),
		publish(`-1.5e3`),
		publish(`{"a":[1,{"b":[true,false,null]}],"c":{}}`),
		publish("\r\n\t[ 1 ,\n\t { \"a b\" : \" c  d \" } ]\n "),
		publish(`"<b>&</b>"`),
		publish("\"\u2028\""),
		publish(`"\ud800"`),
		`{"type":"publish","channel":"fuzz","data":1,"data":2}`,
		publish("\"\xff\xfe\""),

		// Publishes with a ref that counts, the last at the length limit.
		publishRef(`"p-17"`),
		publishRef(`"\u0070\ud834\udd1e"`),
		publishRef(`"p","ref":"q"`),
		publishRef(`"` + strings.Repeat(`\"`, 64) + `"`),

		// Refs that do not count.
		publishRef(`"` + strings.Repeat("a", 65) + `"`),
		publishRef(`""`),
		publishRef(`"p\u0001"`),
		publishRef(`17`),
		publishRef(`null`),
		publishRef(`{"id":"p-17"}`),
		`{"type":"subscribe","channel":"fuzz","ref":"p-17"}`,
		`{"type":"unsubscribe","channel":"fuzz","ref":"p-17"}`,

		// A refused publish with a ref. The last is the longest error handle can
		// send: the longest channel and the longest ref.
		`{"type":"publish","channel":"fuz","ref":"p-17"}`,
		`{"type":"publish","channel":1,"ref":"p-17"}`,
		`{"type":"publish","channel":"` + strings.Repeat(`\u0001`, 128) + `","ref":"` + strings.Repeat(`\"`, 64) + `"}`,

		// Not a message at all, or not one with a known type.
		`{"type":"publish","channel":"fuzz","data":[1,`,
		`["publish","fuzz"]`,
		`{"type":1,"channel":"fuzz"}`,
		`{"type":"nope","channel":"fuzz"}`,
		``,
	} {
		f.Add([]byte(seed))
	}

	// One for all inputs, because each limiter starts a goroutine.
	rl := ratelimit.New(1<<30, 1<<30, time.Hour)
	f.Cleanup(rl.Close)
	// Random, so no input can hold a token that verifies.
	secret, err := auth.GenerateSecret()
	if err != nil {
		f.Fatal(err)
	}
	no := false
	listenOnly := &auth.Scopes{Publish: &no, ChannelPrefixes: []string{"fuzz"}}

	f.Fuzz(func(t *testing.T, raw []byte) {
		for _, scopes := range []*auth.Scopes{nil, listenOnly} {
			// No socket, because handle never touches it, and no rate limits,
			// because the limiter all inputs share would soon refuse every one of
			// them. When handle comes to need another field of Conn, set it here
			// too.
			c := &Conn{
				socketID:      "01J8Z4Q0M3W6B9XKAV5T2C7RPD",
				apiKeyID:      "fuzz-key",
				scopes:        scopes,
				send:          newSendQueue(),
				registry:      registry.NewSyncMap(),
				signingSecret: secret,
				replayCache:   auth.NewReplayCache(),
				fanout:        fanout.NewPerConn(),
				rateLimit:     rl,
				keyIPLimit:    rl,
				keyIPBucket:   "fuzz-key|203.0.113.5",
				connRate:      rate.NewLimiter(rate.Inf, 0),
				controlRate:   rate.NewLimiter(rate.Inf, 0),
				policy:        PolicyDisconnect{},
				closeReq:      make(chan struct{}, 1),
				subs:          map[string]*registry.Channel{},
				limits:        Limits{}.WithDefaults(),
			}
			c.handle(context.Background(), []byte(subscribe("fuzz")))
			if ack := nextFrame(c); !bytes.Contains(ack, []byte(`"subscribed"`)) {
				t.Fatalf("subscribing to fuzz: got %q, want an ack", ack)
			}

			c.handle(context.Background(), raw)
			var got []outbound
			for frame := nextFrame(c); frame != nil; frame = nextFrame(c) {
				got = append(got, checkOutbound(t, raw, frame, scopes == listenOnly))
			}
			// The conn gets its own events, so every message brings one frame. Without
			// this a handle that queued nothing would pass every check. Only an
			// accepted publish with a ref brings two: its event, and the ack with the
			// id of that event.
			accepted := len(got) > 0 && got[0].Type == "event"
			switch {
			case accepted && refOf(raw) != "":
				if len(got) != 2 || got[1].Type != "published" || got[1].ID == "" || got[1].ID != got[0].ID {
					t.Fatalf("want an event and the ack for it, got %+v\nmessage: %q", got, raw)
				}
			case len(got) != 1:
				t.Fatalf("want one frame, got %+v\nmessage: %q", got, raw)
			}
		}
	})
}

// nextFrame takes the oldest queued frame off c, or returns nil when there is
// none.
func nextFrame(c *Conn) []byte {
	select {
	case frame := <-c.send.ch:
		return frame
	default:
		return nil
	}
}

// outbound is a frame that handle queued.
type outbound struct {
	Type, Channel, Op, Ref, ID string
	Data                       json.RawMessage
}

// refOf returns the ref that an answer to raw has to carry, or "" when it must
// not have one: raw is no publish, or its ref is not a string of 1 to 64 bytes
// without control characters.
func refOf(raw []byte) string {
	var sent struct {
		Type string
		Ref  any
	}
	if json.Unmarshal(raw, &sent) != nil || sent.Type != "publish" {
		return ""
	}
	ref, _ := sent.Ref.(string)
	if len(ref) > 64 || strings.ContainsFunc(ref, isControl) {
		return ""
	}
	return ref
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

// checkOutbound fails t unless frame, which handle queued for the message raw,
// is one docs/PROTOCOL.md allows, and returns it. listenOnly says that the conn's
// key may only listen, to channels whose name starts with "fuzz". The rules are
// written out here rather than taken from handler.go, so that a mistake there
// shows.
func checkOutbound(t *testing.T, raw, frame []byte, listenOnly bool) outbound {
	fail := func(why string) {
		t.Helper()
		t.Fatalf("%s\nmessage: %q\nframe: %q", why, raw, frame)
	}

	if !utf8.Valid(frame) {
		fail("the frame is not valid UTF-8, which makes a browser drop the connection")
	}
	var got outbound
	if err := json.Unmarshal(frame, &got); err != nil {
		fail("the frame is not a JSON object: " + err.Error())
	}
	// sendQueue.offer lets an ack or error land on top of a full queue because
	// it is this small.
	if got.Type != "event" && len(frame) > 1024 {
		fail("a frame that is not an event is over 1 KiB")
	}
	// Of the errors, those that answer a publish name it as their op. One for a
	// message that made no sense carries nothing of it.
	want := ""
	if got.Type == "published" || got.Type == "error" && got.Op == "publish" {
		want = refOf(raw)
	}
	if got.Ref != want {
		fail("the ref is not the one of the publish")
	}

	switch got.Type {
	case "error", "unsubscribed":
	case "published":
		if listenOnly {
			fail("ack for a publish from a key that may not publish")
		}
		if got.Ref == "" {
			fail("ack for a publish that did not ask for one")
		}
		if got.Channel != "fuzz" {
			fail("ack for a publish on a channel the conn is not subscribed to")
		}
	case "subscribed":
		name := got.Channel
		switch {
		case name == "" || len(name) > 128:
			fail("subscribed to a name that is not 1 to 128 bytes")
		case strings.ContainsFunc(name, isControl):
			fail("subscribed to a name with a control character")
		case strings.HasPrefix(name, "_") && name != "_wirefan-stats":
			fail("subscribed to a reserved name")
		case strings.HasPrefix(name, "private-") || strings.HasPrefix(name, "presence-"):
			fail("subscribed to a private or presence channel without a valid token")
		case listenOnly && !strings.HasPrefix(name, "fuzz") && name != "_wirefan-stats":
			fail("subscribed to a channel the key may not use")
		}
	case "event":
		if listenOnly {
			fail("event from a key that may not publish")
		}
		if got.Channel != "fuzz" {
			fail("event on a channel the conn is not subscribed to")
		}
		sent := struct {
			Data json.RawMessage `json:"data"`
		}{Data: json.RawMessage("null")} // what an absent data is relayed as
		if err := json.Unmarshal(raw, &sent); err != nil {
			fail("event for a message that does not decode: " + err.Error())
		}
		var want bytes.Buffer
		if err := json.Compact(&want, sent.Data); err != nil {
			fail("event for data that is not JSON: " + err.Error())
		}
		if !bytes.Equal(got.Data, want.Bytes()) {
			fail("event data is not the published data, compacted")
		}
	default:
		fail("unknown frame type")
	}
	return got
}
