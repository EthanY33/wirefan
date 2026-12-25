package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"reflect"
	"testing"

	"github.com/EthanY33/wirefan/internal/auth"
	"github.com/oklog/ulid/v2"
)

func runStoreTests(t *testing.T, factory func(t *testing.T) Store) {
	t.Run("CreateAndLookup", func(t *testing.T) {
		s := factory(t)
		defer func() { _ = s.Close() }()
		ctx := context.Background()
		k, err := s.CreateKey(ctx, "test", "hash1")
		if err != nil {
			t.Fatalf("CreateKey: %v", err)
		}
		got, err := s.LookupKey(ctx, k.ID)
		if err != nil {
			t.Fatalf("LookupKey: %v", err)
		}
		if got.Name != "test" || got.SecretHash != "hash1" {
			t.Errorf("got %+v", got)
		}
	})
	t.Run("LookupMissing", func(t *testing.T) {
		s := factory(t)
		defer func() { _ = s.Close() }()
		_, err := s.LookupKey(context.Background(), "nope")
		if !errors.Is(err, ErrKeyNotFound) {
			t.Fatalf("want ErrKeyNotFound, got %v", err)
		}
	})
	t.Run("Revoke", func(t *testing.T) {
		s := factory(t)
		defer func() { _ = s.Close() }()
		ctx := context.Background()
		k, _ := s.CreateKey(ctx, "x", "h")
		if err := s.RevokeKey(ctx, k.ID); err != nil {
			t.Fatal(err)
		}
		got, err := s.LookupKey(ctx, k.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.RevokedAt == nil {
			t.Fatal("expected RevokedAt set")
		}
	})
	t.Run("List", func(t *testing.T) {
		s := factory(t)
		defer func() { _ = s.Close() }()
		ctx := context.Background()
		_, _ = s.CreateKey(ctx, "a", "h1")
		_, _ = s.CreateKey(ctx, "b", "h2")
		got, err := s.ListKeys(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 {
			t.Errorf("want 2 keys, got %d", len(got))
		}
	})
	t.Run("Scopes", func(t *testing.T) {
		s := factory(t)
		defer func() { _ = s.Close() }()
		ctx := context.Background()
		no := false
		scopes := &auth.Scopes{Publish: &no, ChannelPrefixes: []string{"public-news-", `<"é">-`}}
		limited, err := s.CreateScopedKey(ctx, "browser", "h1", scopes)
		if err != nil {
			t.Fatalf("CreateScopedKey: %v", err)
		}
		full, err := s.CreateKey(ctx, "app server", "h2")
		if err != nil {
			t.Fatalf("CreateKey: %v", err)
		}
		keys, err := s.ListKeys(ctx)
		if err != nil || len(keys) != 2 {
			t.Fatalf("ListKeys = %+v, %v, want 2 keys", keys, err)
		}
		keys = append(keys, limited, full)
		for _, id := range []string{limited.ID, full.ID} {
			k, err := s.LookupKey(ctx, id)
			if err != nil {
				t.Fatalf("LookupKey: %v", err)
			}
			keys = append(keys, k)
		}
		for _, k := range keys {
			want := scopes
			if k.ID == full.ID {
				want = nil
			}
			if !reflect.DeepEqual(k.Scopes, want) {
				t.Errorf("key %s has scopes %+v, want %+v", k.Name, k.Scopes, want)
			}
		}
	})
	// An id made with ulid.Make can be worked out from other ids that clients see.
	t.Run("IDFromCryptoRand", func(t *testing.T) {
		s := factory(t)
		defer func() { _ = s.Close() }()
		random := bytes.Repeat([]byte{0xa5}, 10)
		reader := rand.Reader
		defer func() { rand.Reader = reader }()
		rand.Reader = bytes.NewReader(random)
		k, err := s.CreateKey(context.Background(), "x", "h")
		if err != nil {
			t.Fatal(err)
		}
		id, err := ulid.ParseStrict(k.ID)
		if err != nil {
			t.Fatalf("key id %q: %v", k.ID, err)
		}
		if !bytes.Equal(id.Entropy(), random) {
			t.Errorf("random part of the key id = %x, want %x from crypto/rand", id.Entropy(), random)
		}
	})
	t.Run("Probe", func(t *testing.T) {
		s := factory(t)
		defer func() { _ = s.Close() }()
		ctx := context.Background()
		if err := s.Probe(ctx); err != nil {
			t.Errorf("without keys: %v", err)
		}
		_, _ = s.CreateKey(ctx, "a", "h1")
		if err := s.Probe(ctx); err != nil {
			t.Errorf("with a key: %v", err)
		}
	})
}
