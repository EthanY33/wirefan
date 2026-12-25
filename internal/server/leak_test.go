package server

import (
	"context"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EthanY33/wirefan/internal/auth"
	"github.com/EthanY33/wirefan/internal/conn"
	"github.com/EthanY33/wirefan/internal/fanout"
	"github.com/EthanY33/wirefan/internal/hub"
	"github.com/EthanY33/wirefan/internal/ratelimit"
	"github.com/EthanY33/wirefan/internal/registry"
	"github.com/EthanY33/wirefan/internal/store"
	"github.com/coder/websocket"
)

// TestNoGoroutineLeakAfterChurn proves the leak invariant for every fanout
// the --fanout flag can select. The sharded pool's workers spin up before
// the baseline sample, so this test proves connection churn leaks nothing
// on top of them; it cannot observe pool teardown (Close runs in cleanup,
// after the assertion). Worker exit after Close is proven separately by
// TestShardedPoolWorkersExitOnClose in internal/fanout.
func TestNoGoroutineLeakAfterChurn(t *testing.T) {
	t.Run("fanout=per-conn", func(t *testing.T) {
		testNoGoroutineLeakAfterChurn(t, fanout.NewPerConn())
	})
	t.Run("fanout=sharded", func(t *testing.T) {
		f := fanout.NewShardedPool(4)
		t.Cleanup(func() { _ = f.Close() })
		testNoGoroutineLeakAfterChurn(t, f)
	})
}

func testNoGoroutineLeakAfterChurn(t *testing.T, fan fanout.Fanout) {
	// Set up handler dependencies first so their persistent goroutines (rate-limiter
	// gcLoop, fanout workers, etc) are part of the baseline rather than counted as leaks.
	s := store.NewMemory()
	secret, _ := auth.GenerateSecret()
	k, _ := s.CreateKey(context.Background(), "t", auth.HashSecret(secret))
	rl := ratelimit.New(100, 200, time.Hour)
	t.Cleanup(rl.Close)
	perAddress := ratelimit.New(100, 200, time.Hour)
	t.Cleanup(perAddress.Close)

	h := NewUpgradeHandler(UpgradeDeps{
		Store:          s,
		AllowedOrigins: []string{"*"},
		Registry:       registry.NewSyncMap(),
		SigningSecret:  "test-signing-secret",
		Fanout:         fan,
		RateLimit:      rl,
		KeyIPLimit:     perAddress,
		Policy:         conn.PolicyDisconnect{},
		Hub:            hub.New(),
	})
	srv := httptest.NewServer(h)
	defer srv.Close()
	wsURL := strings.Replace(srv.URL, "http", "ws", 1) + "/v1/connect?key=" + k.ID

	// Warm up: dial once and let it close so initial httptest goroutines are spun up
	// and the baseline includes them. Otherwise the baseline is captured too early
	// and post-churn count drifts.
	{
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		c, _, err := websocket.Dial(ctx, wsURL, nil)
		cancel()
		if err == nil {
			_ = c.Close(websocket.StatusNormalClosure, "")
		}
	}
	// Let the warm-up conn fully unwind before sampling baseline
	time.Sleep(100 * time.Millisecond)

	base := runtime.NumGoroutine()

	var wg sync.WaitGroup
	for i := 0; i < 1000; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			c, _, err := websocket.Dial(ctx, wsURL, nil)
			if err != nil {
				return
			}
			_ = c.Close(websocket.StatusNormalClosure, "")
		}()
	}
	wg.Wait()

	// Allow ws server-side goroutines to drain.
	//
	// Tolerance note: per-conn goroutines (read/write pumps) would produce
	// thousands of extra entries if leaking — 2 goroutines × 1000 conns.
	// The threshold below catches real leaks while tolerating httptest /
	// coder-websocket / net.http background bookkeeping that varies by
	// platform (Windows vs Linux, race vs no-race, Go version). Linux CI
	// commonly retains ~6 extra after churn; Windows local typically <=2.
	const tolerance = 30
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= base+tolerance {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("goroutine leak suspected: base=%d after=%d (tolerance %d; real per-conn leak would be ~2000)",
		base, runtime.NumGoroutine(), tolerance)
}

// TestNoGoroutineLeakAfterHubCloses extends the leak invariant to the hub's
// goroutine-spawning close paths: Hub.CloseKey (key revoke) and Hub.Drain
// (shutdown) each run one close handshake per conn in its own goroutine.
// Both must leave nothing behind once the conns are gone, and so must the
// conns Run refuses because their key was closed before Hub.Add.
func TestNoGoroutineLeakAfterHubCloses(t *testing.T) {
	s := store.NewMemory()
	secret, _ := auth.GenerateSecret()
	k, _ := s.CreateKey(context.Background(), "t", auth.HashSecret(secret))
	k2, _ := s.CreateKey(context.Background(), "t2", auth.HashSecret(secret))
	rl := ratelimit.New(100, 200, time.Hour)
	t.Cleanup(rl.Close)
	h := hub.New()
	srv := httptest.NewServer(NewUpgradeHandler(UpgradeDeps{
		Store:          s,
		AllowedOrigins: []string{"*"},
		Registry:       registry.NewSyncMap(),
		SigningSecret:  "test-signing-secret",
		Fanout:         fanout.NewPerConn(),
		RateLimit:      rl,
		Policy:         conn.PolicyDisconnect{},
		Hub:            h,
	}))
	defer srv.Close()
	wsBase := strings.Replace(srv.URL, "http", "ws", 1) + "/v1/connect?key="

	// Warm up so httptest's own goroutines are part of the baseline.
	if c, _, err := websocket.Dial(context.Background(), wsBase+k.ID, nil); err == nil {
		_ = c.Close(websocket.StatusNormalClosure, "")
	}
	time.Sleep(100 * time.Millisecond)
	base := runtime.NumGoroutine()

	// dial opens n clients on keyID that keep reading (so they answer the
	// close handshake) until their conn ends.
	var readers sync.WaitGroup
	dial := func(keyID string, n int) {
		for i := 0; i < n; i++ {
			c, _, err := websocket.Dial(context.Background(), wsBase+keyID, nil)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			readers.Add(1)
			go func() {
				defer readers.Done()
				for {
					if _, _, err := c.Read(context.Background()); err != nil {
						_ = c.CloseNow()
						return
					}
				}
			}()
		}
	}

	const n = 100
	dial(k.ID, n)
	waitForLen(t, h, n)
	if got := h.CloseKey(k.ID, websocket.StatusPolicyViolation, "key revoked"); got != n {
		t.Fatalf("CloseKey closed %d conns, want %d", got, n)
	}
	waitForLen(t, h, 0)

	// The key is still valid in the store, so these upgrades reach Run,
	// where Hub.Add refuses them.
	dial(k.ID, n)
	readers.Wait()
	if l := h.Len(); l != 0 {
		t.Fatalf("hub tracks %d conns on a closed key", l)
	}

	dial(k2.ID, n)
	waitForLen(t, h, n)
	drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h.Drain(drainCtx, 5*time.Second)
	waitForLen(t, h, 0)
	readers.Wait()

	const tolerance = 30
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= base+tolerance {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("goroutine leak suspected after CloseKey/Drain: base=%d after=%d (tolerance %d)",
		base, runtime.NumGoroutine(), tolerance)
}
