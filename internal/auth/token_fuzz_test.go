package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

// base64url is the alphabet a token's MAC is written in.
const base64url = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"

// farExpiry is so far off that no test here depends on how long it takes.
var farExpiry = time.Date(2100, time.January, 1, 0, 0, 0, 0, time.UTC)

// TestTokenRejectsChangedByte changes one byte of a token at a time, in every
// position and to every byte that might still pass there. None may verify.
//
// Three per token used to. A 32-byte MAC takes 43 base64 characters and leaves
// two bits of the last one unused, and the decoder ignored what they were.
func TestTokenRejectsChangedByte(t *testing.T) {
	const (
		secret   = "s"
		socketID = "01J8Z4Q0M3W6B9XKAV5T2C7RPD"
		channel  = "private-x"
	)
	for i := 0; i < 20; i++ {
		tok, err := SignToken(secret, socketID, channel, farExpiry)
		if err != nil {
			t.Fatal(err)
		}
		// An app server that hands the token on with a line break behind it
		// works, and has to go on working in 1.x.
		for _, good := range []string{tok, tok + "\n", tok + "\r\n"} {
			if err := VerifyToken(secret, socketID, channel, good); err != nil {
				t.Fatalf("%q: %v", good, err)
			}
		}

		for pos := 0; pos < len(tok); pos++ {
			changed := []byte(tok)
			for _, b := range []byte(base64url + ":+= \r\n\x00\xff") {
				if b == tok[pos] {
					continue
				}
				changed[pos] = b
				if VerifyToken(secret, socketID, channel, string(changed)) == nil {
					t.Errorf("verifies with byte %d of %d changed from %q to %q: %q", pos+1, len(tok), tok[pos], b, changed)
				}
			}
		}
		if VerifyToken(secret, "01J8Z4Q0M3W6B9XKAV5T2C7RPE", channel, tok) == nil {
			t.Error("verifies for another socket id")
		}
		if VerifyToken(secret, socketID, "private-y", tok) == nil {
			t.Error("verifies for another channel")
		}
		if t.Failed() {
			return // the other tokens would only repeat it
		}
	}
}

// TestReplayCacheOneWinner uses one token from 64 goroutines at the same
// moment. It is good for one subscribe, so exactly one of them may pass.
func TestReplayCacheOneWinner(t *testing.T) {
	const uses = 64
	tok, err := SignToken("s", "sock1", "private-x", farExpiry)
	if err != nil {
		t.Fatal(err)
	}
	cache := NewReplayCache()
	results := make(chan error, uses)

	// Hold them all up at the cache's lock first. Left to chance they hardly
	// ever met there, and a cache that looked for the jti under one lock and
	// recorded it under another still passed. Taking the lock back a few times
	// keeps them waiting for over a millisecond, and then a sync.Mutex goes to
	// its waiters in turn (starvation mode): in such a cache all 64 look before
	// the first one records.
	cache.mu.Lock()
	for i := 0; i < uses; i++ {
		go func() {
			results <- VerifyTokenAgainst("s", "sock1", "private-x", tok, cache)
		}()
	}
	for i := 0; i < 5; i++ {
		time.Sleep(2 * time.Millisecond)
		cache.mu.Unlock()
		cache.mu.Lock()
	}
	cache.mu.Unlock()

	passed := 0
	for i := 0; i < uses; i++ {
		if err := <-results; err == nil {
			passed++
		} else if !errors.Is(err, ErrTokenReplayed) {
			t.Errorf("want ErrTokenReplayed, got %v", err)
		}
	}
	if passed != 1 {
		t.Fatalf("%d of %d simultaneous uses of one token passed, want 1", passed, uses)
	}
}

// FuzzVerifyToken checks arbitrary tokens for arbitrary sockets and channels.
// Only the one valid token among the seeds may pass, and only once.
func FuzzVerifyToken(f *testing.F) {
	const (
		secret = "fuzz-secret"
		jti    = "0123456789abcdef0123456789abcdef"
		// Signed for a socket id with a '|' in it, like the token in
		// TestTokenFieldShiftForgery, so that the shifted seed below would
		// verify under a MAC layout that lets bytes move between fields.
		socketID = "01J8Z4Q0M3W6B9XKAV5T2C7RPD|private-victim"
		channel  = "private-attacker"
	)
	// Not from SignToken, which picks a random jti: every fuzz worker is a
	// process of its own, and they have to agree on the valid token.
	expMs := farExpiry.UnixMilli()
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(macPayload(expMs, socketID, channel, jti)))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	exp := strconv.FormatInt(expMs, 10)
	valid := exp + ":" + jti + ":" + sig
	if err := VerifyToken(secret, socketID, channel, valid); err != nil {
		f.Fatalf("the valid token does not verify: %v", err)
	}

	f.Add(valid, socketID, channel)
	f.Add("+00"+valid+"\r\n", socketID, channel) // passes too, see below
	f.Add(valid, "01J8Z4Q0M3W6B9XKAV5T2C7RPD", channel)
	f.Add(valid, socketID, "private-other")
	f.Add(exp+":"+channel+"|"+jti+":"+sig, "01J8Z4Q0M3W6B9XKAV5T2C7RPD", "private-victim")
	// The last character with one of its two unused bits set.
	last := len(valid) - 1
	f.Add(valid[:last]+string(base64url[strings.IndexByte(base64url, valid[last])+1]), socketID, channel)
	f.Add(valid+"=", socketID, channel)
	f.Add(exp+":"+strings.ToUpper(jti)+":"+sig, socketID, channel)
	f.Add("1714932000000:"+jti+":"+sig, socketID, channel)       // expired
	f.Add("-"+valid, socketID, channel)                          // expired before 1970
	f.Add("9223372036854775808:"+jti+":"+sig, socketID, channel) // does not fit an int64
	f.Add("1714932000000:9f8a...c41d:VXNl...c2lnbg", socketID, channel)
	f.Add("a:b", socketID, channel)
	f.Add("", "", "")

	f.Fuzz(func(t *testing.T, tok, sock, ch string) {
		cache := NewReplayCache()
		if err := VerifyTokenAgainst(secret, sock, ch, tok, cache); err != nil {
			if !errors.Is(err, ErrTokenMalformed) && !errors.Is(err, ErrTokenExpired) && !errors.Is(err, ErrTokenInvalid) {
				t.Fatalf("%q: %v is not an error a first use can get", tok, err)
			}
			return
		}

		// It passed. The valid token has a few other spellings that do: a plus
		// sign or zeros before the expiry, and line breaks in the signature.
		parts := strings.SplitN(tok, ":", 3)
		parts[0] = strings.TrimLeft(strings.TrimPrefix(parts[0], "+"), "0")
		parts[2] = strings.NewReplacer("\r", "", "\n", "").Replace(parts[2])
		if strings.Join(parts, ":") != valid || sock != socketID || ch != channel {
			t.Fatalf("%q verified for socket %q and channel %q", tok, sock, ch)
		}
		// They share its jti, so using one of them uses it up.
		if err := VerifyTokenAgainst(secret, socketID, channel, valid, cache); !errors.Is(err, ErrTokenReplayed) {
			t.Fatalf("after %q was used, the valid token got %v, want ErrTokenReplayed", tok, err)
		}
	})
}
