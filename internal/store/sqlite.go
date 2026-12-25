package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/EthanY33/wirefan/internal/auth"
	_ "github.com/mattn/go-sqlite3"
)

type sqliteStore struct{ db *sql.DB }

// validateDBPath rejects values that would let a misconfigured operator
// smuggle additional DSN parameters or pick a different DB. The --db-path
// flag flows operator config straight into here, so the guard catches
// operator mistakes before they become attack surface.
func validateDBPath(path string) error {
	if path == "" {
		return errors.New("db path is empty")
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("db path must be absolute (got %q)", path)
	}
	if strings.ContainsAny(path, "?#\x00\n\r") {
		return fmt.Errorf("db path contains forbidden character (got %q)", path)
	}
	return nil
}

func NewSQLite(path string) (Store, error) {
	if err := validateDBPath(path); err != nil {
		return nil, err
	}
	// Inspect an existing file over a read-only connection first: opening
	// with the WAL DSN rewrites the journal-mode header bytes even when
	// migrate then refuses, and refusal must leave a file wirefan does not
	// own untouched.
	if err := preflight(path, migrations); err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	db, err := sql.Open("sqlite3", path+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	if err := migrate(db, migrations); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return &sqliteStore{db: db}, nil
}

func (s *sqliteStore) CreateKey(ctx context.Context, name, secretHash string) (Key, error) {
	return s.CreateScopedKey(ctx, name, secretHash, nil)
}

func (s *sqliteStore) CreateScopedKey(ctx context.Context, name, secretHash string, scopes *auth.Scopes) (Key, error) {
	k := Key{ID: newKeyID(), Name: name, SecretHash: secretHash, Scopes: scopes, CreatedAt: time.Now().UTC()}
	var scopesJSON any // NULL for a key with full access
	if scopes != nil {
		b, err := json.Marshal(scopes)
		if err != nil {
			return Key{}, err
		}
		scopesJSON = string(b)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO keys(id,name,secret_hash,created_at,scopes) VALUES(?,?,?,?,?)`,
		k.ID, k.Name, k.SecretHash, k.CreatedAt.UnixMilli(), scopesJSON)
	return k, err
}

// keyColumns are the columns that scanKey reads, in its order.
const keyColumns = `id,name,secret_hash,secret_hash_prev,prev_expires_at,created_at,revoked_at,scopes`

// scanKey reads one row of keyColumns. Scopes it cannot read are an error, not
// a key without any: the server then answers 503 for the key instead of giving
// it full access.
func scanKey(row interface{ Scan(dest ...any) error }) (Key, error) {
	var k Key
	var createdMs int64
	var prevMs, revokedMs sql.NullInt64
	var prevHash, scopesJSON sql.NullString
	if err := row.Scan(&k.ID, &k.Name, &k.SecretHash, &prevHash, &prevMs, &createdMs, &revokedMs, &scopesJSON); err != nil {
		return Key{}, err
	}
	k.PrevSecretHash = prevHash.String
	if prevMs.Valid {
		t := time.UnixMilli(prevMs.Int64).UTC()
		k.PrevExpiresAt = &t
	}
	k.CreatedAt = time.UnixMilli(createdMs).UTC()
	if revokedMs.Valid {
		t := time.UnixMilli(revokedMs.Int64).UTC()
		k.RevokedAt = &t
	}
	if scopesJSON.Valid {
		scopes, err := auth.ParseScopes([]byte(scopesJSON.String))
		if err != nil {
			return Key{}, fmt.Errorf("key %s: %w", k.ID, err)
		}
		k.Scopes = scopes
	}
	return k, nil
}

func (s *sqliteStore) LookupKey(ctx context.Context, id string) (Key, error) {
	k, err := scanKey(s.db.QueryRowContext(ctx, `SELECT `+keyColumns+` FROM keys WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Key{}, ErrKeyNotFound
	}
	return k, err
}

func (s *sqliteStore) ListKeys(ctx context.Context) ([]Key, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+keyColumns+` FROM keys`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Key
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *sqliteStore) RevokeKey(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE keys SET revoked_at=? WHERE id=?`, time.Now().UTC().UnixMilli(), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrKeyNotFound
	}
	return nil
}

func (s *sqliteStore) RotateSecret(ctx context.Context, id, newHash string, prevUntil *time.Time) (Key, error) {
	// Also stops at a row that cannot be read, while the old secret is still there.
	if _, err := s.LookupKey(ctx, id); err != nil {
		return Key{}, err
	}
	var prevMs any // NULL drops the old secret
	if prevUntil != nil {
		prevMs = prevUntil.UnixMilli()
	}
	// One statement, so that a revoke or another rotate at the same moment comes
	// before it or after it. In SET, secret_hash is still the old one.
	k, err := scanKey(s.db.QueryRowContext(ctx, `
		UPDATE keys
		SET secret_hash_prev = CASE WHEN ?1 IS NULL THEN NULL ELSE secret_hash END,
		    prev_expires_at = ?1,
		    secret_hash = ?2
		WHERE id = ?3 AND revoked_at IS NULL
		RETURNING `+keyColumns, prevMs, newHash, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Key{}, ErrKeyRevoked
	}
	return k, err
}

// Probe reads a column that is not in the index on ids. SQLite would take an id
// from that index and not notice that the table cannot be read.
func (s *sqliteStore) Probe(ctx context.Context) error {
	var hash string
	err := s.db.QueryRowContext(ctx, `SELECT secret_hash FROM keys LIMIT 1`).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

func (s *sqliteStore) Close() error { return s.db.Close() }
