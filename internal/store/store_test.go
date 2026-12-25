package store

import (
	"context"
	"errors"
	"testing"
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
