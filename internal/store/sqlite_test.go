package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EthanY33/wirefan/internal/auth"
)

func TestSQLiteStore(t *testing.T) {
	runStoreTests(t, func(t *testing.T) Store {
		path := filepath.Join(t.TempDir(), "test.db")
		s, err := NewSQLite(path)
		if err != nil {
			t.Fatalf("NewSQLite: %v", err)
		}
		return s
	})
}

// TestSQLiteDamagedScopes proves that a key whose scopes cannot be read is an
// error that names the key. If it came back without scopes it would have full
// access. A rotate fails and leaves the secret alone, because nobody would be
// told the new one. The key can still be revoked.
func TestSQLiteDamagedScopes(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := NewSQLite(path)
	if err != nil {
		t.Fatalf("NewSQLite: %v", err)
	}
	defer func() { _ = s.Close() }()
	no := false
	k, err := s.CreateScopedKey(ctx, "n", "hash", &auth.Scopes{Publish: &no})
	if err != nil {
		t.Fatalf("CreateScopedKey: %v", err)
	}

	for _, damaged := range []string{``, `{"publish":fal`, `null`, `{}`, `{"publish":false,"subscribe":false}`, `{"channel_prefixes":[]}`} {
		execRaw(t, path, `UPDATE keys SET scopes='`+damaged+`'`)
		if got, err := s.LookupKey(ctx, k.ID); err == nil || errors.Is(err, ErrKeyNotFound) || !strings.Contains(err.Error(), k.ID) {
			t.Errorf("scopes %q: LookupKey = %+v, %v, want an error with the key id", damaged, got, err)
		}
		if got, err := s.ListKeys(ctx); err == nil || !strings.Contains(err.Error(), k.ID) {
			t.Errorf("scopes %q: ListKeys = %+v, %v, want an error with the key id", damaged, got, err)
		}
		if got, err := s.RotateSecret(ctx, k.ID, "new", nil); err == nil || !strings.Contains(err.Error(), k.ID) {
			t.Errorf("scopes %q: RotateSecret = %+v, %v, want an error with the key id", damaged, got, err)
		}
	}
	execRaw(t, path, `UPDATE keys SET scopes=NULL`)
	if got, err := s.LookupKey(ctx, k.ID); err != nil || got.SecretHash != "hash" {
		t.Errorf("after the failed rotates: %+v, %v, want the first secret hash", got, err)
	}
	if err := s.RevokeKey(ctx, k.ID); err != nil {
		t.Errorf("RevokeKey: %v", err)
	}
}

// TestSQLiteReopenEscapesPreflightPath reopens a store whose path holds
// characters with URI meaning. The preflight travels as a file: URI, so an
// unescaped "%41" would be decoded to "A" and the read-only open would miss
// the real file (mode=ro cannot create one) and fail the reopen.
func TestSQLiteReopenEscapesPreflightPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "odd dir %41", "key store %2F.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	s, err := NewSQLite(path)
	if err != nil {
		t.Fatalf("NewSQLite: %v", err)
	}
	k, err := s.CreateKey(context.Background(), "n", "hash")
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s, err = NewSQLite(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.LookupKey(context.Background(), k.ID); err != nil {
		t.Fatalf("LookupKey after reopen: %v", err)
	}
}
