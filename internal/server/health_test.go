package server

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/EthanY33/wirefan/internal/store"
)

func TestHealthOK(t *testing.T) {
	h := NewHealthHandler()
	req := httptest.NewRequest("GET", "/v1/health", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rec.Code)
	}
}

func TestHealth503OnDrain(t *testing.T) {
	h := NewHealthHandler()
	h.SetDraining(true)
	req := httptest.NewRequest("GET", "/v1/health", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %d", rec.Code)
	}
}

// hungStore is a Store whose LookupKey answers only once its context ends.
type hungStore struct{ store.Store }

func (hungStore) LookupKey(ctx context.Context, _ string) (store.Key, error) {
	<-ctx.Done()
	return store.Key{}, ctx.Err()
}

// TestReady: /v1/health never asks the key store, so it stayed green while
// every new connection was refused with "key store unavailable". /v1/ready has
// to fail in that state. It goes through New, so it also covers the route on
// the public listener and the draining flag it shares with /v1/health.
func TestReady(t *testing.T) {
	get := func(ctx context.Context, s *Server, path string) (int, string) {
		rec := httptest.NewRecorder()
		s.mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil).WithContext(ctx))
		return rec.Code, strings.TrimSpace(rec.Body.String())
	}
	expect := func(t *testing.T, s *Server, path string, code int, body string) {
		t.Helper()
		if c, b := get(context.Background(), s, path); c != code || b != body {
			t.Errorf("GET %s = %d %q, want %d %q", path, c, b, code, body)
		}
	}
	const unavailable = http.StatusServiceUnavailable
	broken := failingLookupStore{store.NewMemory(), errors.New("disk I/O error")}

	t.Run("working store", func(t *testing.T) {
		logs := captureLogs(t)
		expect(t, New(Config{}, Deps{Store: store.NewMemory()}), "/v1/ready", http.StatusOK, "ready")
		if out := logs.String(); out != "" {
			t.Errorf("a check that passes must not log; log output: %q", out)
		}
	})

	t.Run("store that fails", func(t *testing.T) {
		logs := captureLogs(t)
		expect(t, New(Config{}, Deps{Store: broken}), "/v1/ready", unavailable, "key store unavailable")
		if out := logs.String(); !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "disk I/O error") {
			t.Errorf("the cause was not logged as an error; log output: %q", out)
		}
	})

	t.Run("store that hangs", func(t *testing.T) {
		logs := captureLogs(t)
		s := New(Config{}, Deps{Store: hungStore{}})
		// The clock in here is fake and jumps ahead whenever everything waits.
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			expect(t, s, "/v1/ready", unavailable, "key store unavailable")
			if d := time.Since(start); d != time.Second {
				t.Errorf("answered after %v, want 1s", d)
			}
		})
		if out := logs.String(); !strings.Contains(out, "level=ERROR") {
			t.Errorf("a store that hangs was not logged as an error; log output: %q", out)
		}
	})

	// The lookup failed only because nobody waits for the answer any more.
	t.Run("caller that went away", func(t *testing.T) {
		logs := captureLogs(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		get(ctx, New(Config{}, Deps{Store: hungStore{}}), "/v1/ready")
		if out := logs.String(); out != "" {
			t.Errorf("a caller that went away must not log; log output: %q", out)
		}
	})

	// Draining is the answer during shutdown whatever state the store is in.
	t.Run("draining", func(t *testing.T) {
		s := New(Config{}, Deps{Store: broken})
		s.health.SetDraining(true)
		expect(t, s, "/v1/ready", unavailable, "draining")
	})

	// A query that reads no table, such as SELECT 1, would still pass here.
	t.Run("SQLite without its keys table", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "wirefan.db")
		st, err := store.NewSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		s := New(Config{}, Deps{Store: st})
		expect(t, s, "/v1/ready", http.StatusOK, "ready")

		db, err := sql.Open("sqlite3", path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(`DROP TABLE keys`)
		if err := errors.Join(err, db.Close()); err != nil {
			t.Fatal(err)
		}
		expect(t, s, "/v1/ready", unavailable, "key store unavailable")
		expect(t, s, "/v1/connect?key=any", unavailable, "key store unavailable")
		expect(t, s, "/v1/health", http.StatusOK, "ok")
	})

	// The index on key ids is still intact here. SQLite takes the answer for an
	// unknown id from it, so that lookup passes while no real key can be read.
	t.Run("SQLite with a damaged keys table", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "wirefan.db")
		st, err := store.NewSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		key, err := st.CreateKey(context.Background(), "app", "hash")
		if err != nil {
			t.Fatal(err)
		}
		expect(t, New(Config{}, Deps{Store: st}), "/v1/ready", http.StatusOK, "ready")
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}

		db, err := sql.Open("sqlite3", path)
		if err != nil {
			t.Fatal(err)
		}
		var page, size int64
		err = db.QueryRow(`SELECT rootpage, page_size FROM sqlite_master, pragma_page_size WHERE name='keys'`).Scan(&page, &size)
		if err := errors.Join(err, db.Close()); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.WriteAt(bytes.Repeat([]byte{0xff}, int(size)), (page-1)*size)
		if err := errors.Join(err, f.Close()); err != nil {
			t.Fatal(err)
		}

		if st, err = store.NewSQLite(path); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		s := New(Config{}, Deps{Store: st})
		expect(t, s, "/v1/connect?key="+key.ID, unavailable, "key store unavailable")
		expect(t, s, "/v1/ready", unavailable, "key store unavailable")
	})
}
