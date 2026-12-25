package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Schema versioning uses SQLite's PRAGMA user_version.
//
// Version 0 is ambiguous by history: databases created by wirefan v0.2.0
// predate versioning entirely, so a user_version of 0 can mean either a
// genuinely empty database or a populated v0.2.0 database that already
// contains the keys table. The baseline migration is therefore written to
// adopt an existing v0.2.0 keys table in place (never drop or recreate it),
// and a version-0 database is refused unless it is either empty or contains
// exactly one table, keys, matching the v0.2.0 shape (constraints included),
// because anything else is not a database wirefan created.
//
// Each migration runs inside a single transaction that also bumps
// user_version. The transaction is opened with BEGIN IMMEDIATE and re-reads
// user_version after taking the write lock, so two processes racing to open
// the same file apply each migration at most once, and a crash mid-migration
// rolls back the schema change and the version bump together.
//
// Refusals are read-only: NewSQLite inspects an existing file over a
// read-only (mode=ro) preflight connection before the writable WAL handle
// is opened, so a refused file, and its -wal if it has one, is left
// byte-for-byte unmodified, and a cleanly closed one gains no -wal or -shm.

// execer is the statement surface a migration step gets: the
// transaction-scoped connection that applyMigration drives with
// BEGIN IMMEDIATE.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// migration is one schema step. apply must be idempotent-safe only with
// respect to the state left by the previous version; the runner guarantees
// it executes at most once per database.
type migration struct {
	version int
	name    string
	apply   func(tx execer) error
}

const createKeysTableSQL = `
CREATE TABLE IF NOT EXISTS keys (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    secret_hash TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    revoked_at INTEGER
);
`

// migrations is the ordered, append-only list of schema steps. Versions must
// be contiguous starting at 1; validateMigrations enforces this on every
// open, so a copy-pasted step with an unbumped version fails loudly instead
// of silently never running. Each new step keeps older binaries from opening
// the file, so the release that adds one has to say in CHANGELOG.md that going
// back needs a backup from before it. The runner itself is exercised against
// synthetic lists in migrate_test.go.
var migrations = []migration{
	{
		version: 1,
		name:    "baseline: keys table (v0.2.0 schema)",
		apply: func(tx execer) error {
			// CREATE TABLE IF NOT EXISTS adopts a pre-versioning v0.2.0
			// database without touching its rows, and creates the table
			// fresh on an empty database. Both states converge to the
			// same version-1 schema.
			_, err := tx.Exec(createKeysTableSQL)
			return err
		},
	},
	{
		version: 2,
		name:    "keys.scopes: what a key may do",
		apply: func(tx execer) error {
			// JSON that auth.ParseScopes reads. NULL, which the keys already in
			// the table get, means full access.
			_, err := tx.Exec(`ALTER TABLE keys ADD COLUMN scopes TEXT`)
			return err
		},
	},
	{
		version: 3,
		name:    "keys.secret_hash_prev and prev_expires_at: the secret before a rotate",
		apply: func(tx execer) error {
			// Both are NULL for a key with one secret. The time is in Unix
			// milliseconds, like created_at.
			_, err := tx.Exec(`
ALTER TABLE keys ADD COLUMN secret_hash_prev TEXT;
ALTER TABLE keys ADD COLUMN prev_expires_at INTEGER;
`)
			return err
		},
	},
}

// keyColumn is one column's shape as reported by PRAGMA table_info: name
// plus the NOT NULL and primary-key flags.
type keyColumn struct {
	name    string
	notNull int
	pk      int
}

// v020KeysColumns is the exact column shape of the keys table as shipped in
// v0.2.0, used to validate a pre-versioning database before adopting it.
// Names alone are not enough: a keys table missing the PRIMARY KEY on id
// would accept duplicate ids, making which row authenticates unspecified.
var v020KeysColumns = []keyColumn{
	{"created_at", 1, 0},
	{"id", 0, 1},
	{"name", 1, 0},
	{"revoked_at", 0, 0},
	{"secret_hash", 1, 0},
}

// validateMigrations enforces the append-only contract structurally:
// versions must be contiguous starting at 1.
func validateMigrations(ms []migration) error {
	for i, m := range ms {
		if m.version != i+1 {
			return fmt.Errorf("migration list invalid at index %d: version %d, want %d (versions must be contiguous from 1)", i, m.version, i+1)
		}
	}
	return nil
}

// preflight inspects an existing database file over a read-only connection
// before the writable handle is opened. The writable DSN converts the file
// to WAL journaling as a side effect of merely opening it, which would
// rewrite header bytes even when migrate then refuses; the refusal paths
// must leave a file wirefan does not own untouched.
//
// The connection is opened with mode=ro rather than _query_only.
// query_only only blocks SQL writes: the handle is still read-write at the
// file level, so when it closes as the last connection to a WAL database it
// checkpoints the -wal into the main file and deletes the -wal. A read-only
// handle reads the WAL (so tables committed only there are still seen) but
// cannot checkpoint it.
//
// A read-only handle to a WAL database still creates a missing -wal and
// -shm, and cannot delete them on close. A WAL database closed cleanly has
// no -wal on disk (the usual state), so for that case the connection also
// sets immutable=1, which reads the main file directly with no WAL, no -shm
// and no locks. That is sound because a WAL-mode file changes only through
// a checkpoint, which needs a -wal; a writer would have to open, commit
// and checkpoint within preflight's few reads to race it. When a -wal
// exists, plain mode=ro is kept so commits that live only in it are still
// seen; SQLite may then create a -shm, which holds no database content. A
// rollback-journal file never gets immutable=1: a committing writer
// rewrites it in place and it can carry a hot journal, both of which
// immutable=1 would ignore, and mode=ro creates no files for it anyway.
func preflight(path string, ms []migration) error {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil // fresh database; nothing to inspect
	}
	if err != nil {
		return err
	}
	if fi.Size() == 0 {
		return nil // zero-byte file; SQLite treats it as an empty database
	}
	db, err := openReadOnly(path)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	_, err = checkDatabase(db, ms)
	return err
}

// openReadOnly opens an existing database read-only, with the settings
// explained at preflight.
func openReadOnly(path string) (*sql.DB, error) {
	immutable, err := isCleanWALDatabase(path)
	if err != nil {
		return nil, err
	}
	return sql.Open("sqlite3", readOnlyDSN(path, immutable))
}

// isCleanWALDatabase reports whether path is in WAL mode (header bytes 18
// and 19, the file format write and read versions, are both 2) and has no
// -wal beside it, the state its last connection leaves on a clean close.
// If path is a symlink, SQLite on Unix keeps the -wal beside the file it
// points to, so a -wal there counts as well. A file too short to hold the
// header is reported as not WAL, leaving the verdict to SQLite.
func isCleanWALDatabase(path string) (bool, error) {
	names := []string{path}
	if target, err := filepath.EvalSymlinks(path); err == nil {
		names = append(names, target)
	}
	for _, name := range names {
		if _, err := os.Stat(name + "-wal"); err == nil {
			return false, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	var hdr [20]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		return false, err
	}
	return hdr[18] == 2 && hdr[19] == 2, nil
}

// readOnlyDSN builds the DSN openReadOnly uses for path, adding immutable=1
// when immutable is set. mode=ro is a SQLite URI parameter, and go-sqlite3
// passes a DSN through as a URI only when it starts with "file:" (for any
// other DSN it strips the query before SQLite sees it), so the path has to
// travel as a file: URI. It is percent-escaped so characters with URI
// meaning (%, plus the ? and # that validateDBPath already rejects) stay
// part of the filename instead of being decoded or starting a query. A
// Windows drive path gets a leading slash (file:///C:/...), the form
// SQLite's Windows VFS expects. The NUL/CR/LF guards stay in
// validateDBPath, which NewSQLite runs first.
func readOnlyDSN(path string, immutable bool) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	q := "?mode=ro&_busy_timeout=5000"
	if immutable {
		q = "?mode=ro&immutable=1&_busy_timeout=5000"
	}
	return "file://" + (&url.URL{Path: p}).EscapedPath() + q
}

// migrate brings db up to the newest version in ms, refusing databases from
// the future and version-0 databases wirefan did not create.
func migrate(db *sql.DB, ms []migration) error {
	if err := validateMigrations(ms); err != nil {
		return err
	}
	current, err := checkDatabase(db, ms)
	if err != nil {
		return err
	}
	for _, m := range ms {
		if m.version <= current {
			continue
		}
		if err := applyMigration(db, m); err != nil {
			return fmt.Errorf("migration %d (%s): %w", m.version, m.name, err)
		}
		current = m.version
	}
	return nil
}

// checkDatabase reads the schema version and refuses databases wirefan
// cannot own: future versions, and version-0 files that are neither empty
// nor a v0.2.0 key store. It only reads, so preflight can run it over a
// read-only connection.
//
// Every read runs on one connection inside one read transaction, so the
// version and the table list come from the same snapshot. As separate
// statements on the pool they could straddle a concurrent opener's
// migration and pair a stale version 0 with the migrated tables, refusing
// a database wirefan itself just migrated.
func checkDatabase(db *sql.DB, ms []migration) (int, error) {
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, fmt.Errorf("read schema version: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var current int
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&current); err != nil {
		return 0, fmt.Errorf("read schema version: %w", err)
	}
	latest := 0
	if len(ms) > 0 {
		latest = ms[len(ms)-1].version
	}
	if current > latest {
		return 0, fmt.Errorf("database schema version %d is newer than this binary supports (max %d); refusing to open; upgrade wirefan instead of downgrading the database", current, latest)
	}
	if current == 0 {
		if err := checkPreVersioningDatabase(tx); err != nil {
			return 0, err
		}
	}
	return current, nil
}

// applyMigration runs one migration and the matching user_version bump in a
// single transaction so they commit or roll back together. The transaction
// is opened with BEGIN IMMEDIATE so the write lock is held before the
// version is re-read: two processes racing to open the same file serialize
// here, and the loser sees the winner's version bump and skips.
// database/sql's Begin cannot be used because the driver issues BEGIN
// DEFERRED, which takes no lock until the first write.
func applyMigration(db *sql.DB, m migration) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(ctx, `ROLLBACK`)
		}
	}()

	// Re-read the version now that the write lock is held: a concurrent
	// opener may have applied this migration between the unlocked read in
	// checkDatabase and this transaction.
	var current int
	if err := conn.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&current); err != nil {
		return err
	}
	if current >= m.version {
		return nil // already applied by a concurrent opener
	}

	if err := m.apply(connTx{ctx: ctx, conn: conn}); err != nil {
		return err
	}
	// PRAGMA does not support parameter binding; version is an int under our
	// control, never user input.
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", m.version)); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return err
	}
	committed = true
	return nil
}

// connTx adapts the dedicated migration connection to the execer surface
// migration steps use, scoping every statement to the explicit transaction
// applyMigration drives on that connection.
type connTx struct {
	ctx  context.Context
	conn *sql.Conn
}

func (c connTx) Exec(query string, args ...any) (sql.Result, error) {
	return c.conn.ExecContext(c.ctx, query, args...)
}

// checkPreVersioningDatabase validates a version-0 database. No tables at
// all means a genuinely empty database (fine). Exactly one table named
// "keys" is validated against the v0.2.0 shape. Any other table means the
// file belongs to some other application: running migrations over it would
// write wirefan's table into a foreign database and clobber its
// user_version, so refuse. It reads through checkDatabase's transaction so
// the table list comes from the same snapshot as the version.
func checkPreVersioningDatabase(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return fmt.Errorf("inspect pre-versioning database: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("inspect pre-versioning database: %w", err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("inspect pre-versioning database: %w", err)
	}

	switch {
	case len(tables) == 0:
		return nil // genuinely empty database
	case len(tables) == 1 && tables[0] == "keys":
		return checkV020KeysTable(tx)
	default:
		return fmt.Errorf("database has schema version 0 but contains tables wirefan did not create (%s); refusing to migrate a database that belongs to another application", strings.Join(tables, ", "))
	}
}

// checkV020KeysTable compares the keys table's columns, NOT NULL flags, and
// primary key against the exact v0.2.0 shape; anything else is refused.
func checkV020KeysTable(tx *sql.Tx) error {
	rows, err := tx.Query(`PRAGMA table_info(keys)`)
	if err != nil {
		return fmt.Errorf("inspect keys table: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var cols []keyColumn
	for rows.Next() {
		var (
			cid       int
			name, typ string
			notnull   int
			dflt      sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return fmt.Errorf("inspect keys table: %w", err)
		}
		cols = append(cols, keyColumn{name: name, notNull: notnull, pk: pk})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("inspect keys table: %w", err)
	}
	sort.Slice(cols, func(i, j int) bool { return cols[i].name < cols[j].name })

	if formatColumns(cols) != formatColumns(v020KeysColumns) {
		return fmt.Errorf("database has schema version 0 but its keys table columns (%s) do not match the wirefan v0.2.0 schema (%s); refusing to migrate an unrecognized database",
			formatColumns(cols), formatColumns(v020KeysColumns))
	}
	return nil
}

// formatColumns renders a column shape for comparison and error messages,
// e.g. "created_at notnull, id pk, name notnull, ...".
func formatColumns(cols []keyColumn) string {
	parts := make([]string, len(cols))
	for i, c := range cols {
		s := c.name
		if c.pk != 0 {
			s += " pk"
		}
		if c.notNull != 0 {
			s += " notnull"
		}
		parts[i] = s
	}
	return strings.Join(parts, ", ")
}
