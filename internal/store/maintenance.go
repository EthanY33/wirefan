package store

import (
	"context"
	"errors"
	"fmt"
	"os"
)

// Info is what Check finds in a key database.
type Info struct {
	SchemaVersion    int // the file's PRAGMA user_version
	SupportedVersion int // the newest schema version this binary can open
	Keys             int // rows in the keys table, revoked keys included
}

// Check verifies that the file at path is an intact key database this binary
// can open, and reports what is in it. It only reads, with the settings
// explained at preflight. A missing or empty file is an error here, although
// NewSQLite would make a new database of it.
func Check(ctx context.Context, path string) (Info, error) {
	if err := requireDatabaseFile(path); err != nil {
		return Info{}, err
	}
	info, err := inspect(ctx, path)
	if err != nil {
		return Info{}, fmt.Errorf("check %s: %w", path, err)
	}
	return info, nil
}

// Backup copies the key database at src to dest, which must not exist yet and
// which only its owner can read. src may be in use: the copy is one snapshot
// of it, commits that are still in the -wal included, and writers do not wait
// for it. The copy has to pass Check, and is deleted again if anything fails.
func Backup(ctx context.Context, src, dest string) error {
	if err := validateDBPath(dest); err != nil {
		return err
	}
	if err := requireDatabaseFile(src); err != nil {
		return err
	}
	if err := preflight(src, migrations); err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	// Not left to VACUUM INTO, which fills an existing file if it is empty and
	// makes a new one that other users can read.
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = f.Close()
	if err == nil {
		err = copyDatabase(ctx, src, dest)
	}
	if err != nil {
		return errors.Join(fmt.Errorf("back up %s: %w", src, err), os.Remove(dest))
	}
	return nil
}

// requireDatabaseFile refuses the paths that NewSQLite and preflight accept
// because the server creates its database on first start: one with no file at
// it and one with an empty file.
func requireDatabaseFile(path string) error {
	if err := validateDBPath(path); err != nil {
		return err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fi.Size() == 0 {
		return fmt.Errorf("%s is empty or not a regular file", path)
	}
	return nil
}

// copyDatabase fills the empty file dest with a copy of the database at src.
func copyDatabase(ctx context.Context, src, dest string) error {
	db, err := openReadOnly(src)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, dest); err != nil {
		return err
	}
	// SQLite does not promise that the file has reached the disk.
	f, err := os.OpenFile(dest, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	_, err = Check(ctx, dest)
	return err
}

// inspect is Check for a path that has a file with something in it.
func inspect(ctx context.Context, path string) (Info, error) {
	db, err := openReadOnly(path)
	if err != nil {
		return Info{}, err
	}
	defer func() { _ = db.Close() }()

	info := Info{SupportedVersion: migrations[len(migrations)-1].version}
	if info.SchemaVersion, err = checkDatabase(db, migrations); err != nil {
		return Info{}, err
	}
	// The answer is one row saying ok, or a row for each problem.
	var verdict string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&verdict); err != nil {
		return Info{}, fmt.Errorf("integrity check: %w", err)
	}
	if verdict != "ok" {
		return Info{}, fmt.Errorf("integrity check: %s", verdict)
	}
	// checkDatabase lets a database without a keys table pass, because the
	// server would add it. This does not.
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keys`).Scan(&info.Keys); err != nil {
		return Info{}, fmt.Errorf("count keys: %w", err)
	}
	return info, nil
}
