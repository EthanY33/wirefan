package store

import (
	"context"
	"crypto/rand"
	"errors"
	"time"

	"github.com/EthanY33/wirefan/internal/auth"
	"github.com/oklog/ulid/v2"
)

var (
	ErrKeyNotFound = errors.New("key not found")
	ErrKeyRevoked  = errors.New("key is revoked")
)

type Key struct {
	ID         string
	Name       string
	SecretHash string
	// The secret the key had before the last RotateSecret, and when it stops
	// working. Both are unset if it stopped with the rotate.
	PrevSecretHash string
	PrevExpiresAt  *time.Time
	Scopes         *auth.Scopes // what the key may do, nil for everything
	CreatedAt      time.Time
	RevokedAt      *time.Time
}

type Store interface {
	// CreateKey makes a key with full access.
	CreateKey(ctx context.Context, name, secretHash string) (Key, error)
	CreateScopedKey(ctx context.Context, name, secretHash string, scopes *auth.Scopes) (Key, error)
	LookupKey(ctx context.Context, id string) (Key, error)
	ListKeys(ctx context.Context) ([]Key, error)
	RevokeKey(ctx context.Context, id string) error
	// RotateSecret gives a key a new secret and returns the key. The secret it
	// had becomes the previous one until prevUntil, or is dropped if that is nil.
	// A previous secret from an earlier rotate is dropped either way. It fails
	// with ErrKeyRevoked for a revoked key.
	RotateSecret(ctx context.Context, id, newHash string, prevUntil *time.Time) (Key, error)
	// Probe reads one key, if there is one, and says whether that worked.
	Probe(ctx context.Context) error
	Close() error
}

// newKeyID returns the id of a new key. An id is all it takes to connect with a
// key, so the id of one that may publish must be hard to guess. ulid.Make draws
// on math/rand, for the socket and event ids that clients see as well, and
// anybody who has a few of those could work out the ids made around them.
func newKeyID() string {
	return ulid.MustNew(ulid.Now(), rand.Reader).String()
}
