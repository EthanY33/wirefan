package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// makeKeyDatabase leaves a cleanly closed key database with n keys at path.
func makeKeyDatabase(t *testing.T, path string, n int) {
	t.Helper()
	s, err := NewSQLite(path)
	if err != nil {
		t.Fatalf("NewSQLite: %v", err)
	}
	for range n {
		if _, err := s.CreateKey(context.Background(), "n", "hash"); err != nil {
			t.Fatalf("CreateKey: %v", err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// execRaw runs statements on the database at path, creating it if it is
// missing, and closes it cleanly.
func execRaw(t *testing.T, path string, statements ...string) {
	t.Helper()
	db := openRaw(t, path)
	for _, s := range statements {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}
}

// overwriteRoot writes b at offset into the first page of the table or index
// called name, behind SQLite's back.
func overwriteRoot(t *testing.T, path, name string, offset int64, b []byte) {
	t.Helper()
	db := openRaw(t, path)
	var page, pageSize int64
	if err := db.QueryRow(`SELECT rootpage FROM sqlite_master WHERE name=?`, name).Scan(&page); err != nil {
		t.Fatalf("find root page of %s: %v", name, err)
	}
	if err := db.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
		t.Fatalf("read page size: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	_, err = f.WriteAt(b, (page-1)*pageSize+offset)
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatalf("overwrite %s: %v", path, err)
	}
}

// goodDatabases are the key databases an operator can have.
var goodDatabases = []struct {
	name string
	make func(t *testing.T, path string)
	want Info
}{
	{
		"current",
		func(t *testing.T, path string) { makeKeyDatabase(t, path, 3) },
		Info{SchemaVersion: newestVersion, SupportedVersion: newestVersion, Keys: 3},
	},
	{
		"v0.2.0",
		func(t *testing.T, path string) { makeV020Database(t, path) },
		Info{SchemaVersion: 0, SupportedVersion: newestVersion, Keys: 1},
	},
	{
		"version 1",
		func(t *testing.T, path string) { makeVersionDatabase(t, path, 1) },
		Info{SchemaVersion: 1, SupportedVersion: newestVersion, Keys: 1},
	},
}

// badDatabases are files that Check has to refuse and Backup must not copy.
var badDatabases = []struct {
	name string
	make func(t *testing.T, path string)
	// Part of the error, which also has to name the file. A word on its own can
	// match the path instead, because t.TempDir is named after the test.
	want string
}{
	{"missing", func(*testing.T, string) {}, ""},
	{
		"empty",
		func(t *testing.T, path string) {
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"is empty",
	},
	{
		"not a database",
		func(t *testing.T, path string) {
			if err := os.WriteFile(path, bytes.Repeat([]byte("notes "), 1000), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"file is not a database",
	},
	{
		"truncated",
		func(t *testing.T, path string) {
			makeKeyDatabase(t, path, 3)
			if err := os.Truncate(path, int64(len(fileBytes(t, path))/2)); err != nil {
				t.Fatal(err)
			}
		},
		"malformed",
	},
	{
		"damaged keys table",
		func(t *testing.T, path string) {
			makeKeyDatabase(t, path, 3)
			overwriteRoot(t, path, "keys", 0, bytes.Repeat([]byte{0xff}, 64))
		},
		"",
	},
	{
		"another application's",
		func(t *testing.T, path string) { execRaw(t, path, `CREATE TABLE invoices (id INTEGER)`) },
		"tables wirefan did not create (invoices)",
	},
	{
		"another application's, with a schema version",
		func(t *testing.T, path string) {
			execRaw(t, path, `CREATE TABLE invoices (id INTEGER)`, `PRAGMA user_version = 1`)
		},
		"no such table: keys",
	},
	{
		"newer schema",
		func(t *testing.T, path string) {
			makeKeyDatabase(t, path, 3)
			execRaw(t, path, `PRAGMA user_version = 999`)
		},
		fmt.Sprintf("schema version 999 is newer than this binary supports (max %d)", newestVersion),
	},
}

// TestCheckAcceptsKeyDatabase proves Check reports what is in a key database
// and only reads: neither the file nor its directory changes, even though a
// cleanly closed database has no -wal and a plain read-only connection would
// leave one there.
func TestCheckAcceptsKeyDatabase(t *testing.T) {
	for _, tc := range goodDatabases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "wirefan.db")
			tc.make(t, path)
			dirBefore, before := dirListing(t, dir), fileBytes(t, path)

			got, err := Check(context.Background(), path)
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			if got != tc.want {
				t.Errorf("Check = %+v, want %+v", got, tc.want)
			}
			if after := dirListing(t, dir); !slices.Equal(dirBefore, after) {
				t.Errorf("Check changed the directory: before %v, after %v", dirBefore, after)
			}
			if !bytes.Equal(before, fileBytes(t, path)) {
				t.Error("Check changed the file")
			}
		})
	}
}

// TestCheckRefuses proves Check fails on a file that is no intact key database
// of a version this binary supports, and leaves its directory as it was.
func TestCheckRefuses(t *testing.T) {
	for _, tc := range badDatabases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "wirefan.db")
			tc.make(t, path)
			before := dirListing(t, dir)

			got, err := Check(context.Background(), path)
			if err == nil {
				t.Fatalf("Check = %+v, want an error", got)
			}
			if !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want the path and %q in it", err, tc.want)
			}
			if after := dirListing(t, dir); !slices.Equal(before, after) {
				t.Errorf("Check changed the directory: before %v, after %v", before, after)
			}
		})
	}
}

// TestCheckFindsDamagedIndex covers damage that only an integrity check
// notices. The index on key ids is emptied, so the server would answer 401 to
// every key, while the schema version and the table still read fine.
func TestCheckFindsDamagedIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wirefan.db")
	makeKeyDatabase(t, path, 3)
	// Bytes 3 and 4 of a page say how many entries it has.
	overwriteRoot(t, path, "sqlite_autoindex_keys_1", 3, []byte{0, 0})

	got, err := Check(context.Background(), path)
	if err == nil {
		t.Fatalf("Check = %+v, want an error", got)
	}
	if !strings.Contains(err.Error(), "integrity check") {
		t.Errorf("error = %q, want it to come from the integrity check", err)
	}
}

// TestBackupLiveStore takes a backup while the store is open and another
// connection is in the middle of a write, as it can be in a running server.
// The committed keys are only in the -wal at that point, so a plain copy of
// the file misses them. Check counts them in the open database as well.
func TestBackupLiveStore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	src := filepath.Join(dir, "wirefan.db")
	s, err := NewSQLite(src)
	if err != nil {
		t.Fatalf("NewSQLite: %v", err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.CreateKey(ctx, "active", "hash-1"); err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	revoked, err := s.CreateKey(ctx, "revoked", "hash-2")
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	if err := s.RevokeKey(ctx, revoked.ID); err != nil {
		t.Fatalf("RevokeKey: %v", err)
	}
	committed, err := s.ListKeys(ctx)
	if err != nil {
		t.Fatalf("ListKeys: %v", err)
	}
	plain := filepath.Join(dir, "plain copy.db")
	if err := os.WriteFile(plain, fileBytes(t, src), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := Check(ctx, plain); err == nil && got.Keys == len(committed) {
		t.Fatal("a plain copy has every key; the fixture must keep them in the -wal only")
	}

	w := openRaw(t, src)
	defer func() { _ = w.Close() }()
	tx, err := w.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`INSERT INTO keys(id,name,secret_hash,created_at) VALUES('uncommitted','n','h',0)`); err != nil {
		t.Fatalf("write: %v", err)
	}

	dest := filepath.Join(dir, "backup.db")
	if err := Backup(ctx, src, dest); err != nil {
		t.Fatalf("Backup: %v", err)
	}
	want := Info{SchemaVersion: newestVersion, SupportedVersion: newestVersion, Keys: len(committed)}
	for _, path := range []string{src, dest} {
		if got, err := Check(ctx, path); err != nil || got != want {
			t.Errorf("Check(%s) = %+v, %v, want %+v", filepath.Base(path), got, err, want)
		}
	}
	b, err := NewSQLite(dest)
	if err != nil {
		t.Fatalf("open the backup as a store: %v", err)
	}
	defer func() { _ = b.Close() }()
	got, err := b.ListKeys(ctx)
	if err != nil {
		t.Fatalf("ListKeys on the backup: %v", err)
	}
	if !reflect.DeepEqual(got, committed) {
		t.Errorf("backup holds %+v, want %+v", got, committed)
	}
}

// TestBackupClosedDatabase takes a backup while no server is running. The
// copy keeps the schema version, only its owner can read it, and no other file
// appears beside it or beside the source.
func TestBackupClosedDatabase(t *testing.T) {
	for _, tc := range goodDatabases {
		t.Run(tc.name, func(t *testing.T) {
			srcDir, destDir := t.TempDir(), t.TempDir()
			src, dest := filepath.Join(srcDir, "wirefan.db"), filepath.Join(destDir, "backup.db")
			tc.make(t, src)
			before := dirListing(t, srcDir)

			if err := Backup(context.Background(), src, dest); err != nil {
				t.Fatalf("Backup: %v", err)
			}
			if after := dirListing(t, srcDir); !slices.Equal(before, after) {
				t.Errorf("Backup changed the source directory: before %v, after %v", before, after)
			}
			if files := dirListing(t, destDir); len(files) != 1 {
				t.Errorf("destination directory holds %v, want only the copy", files)
			}
			if got, err := Check(context.Background(), dest); err != nil || got != tc.want {
				t.Errorf("Check(backup) = %+v, %v, want %+v", got, err, tc.want)
			}
			fi, err := os.Stat(dest)
			if err != nil {
				t.Fatal(err)
			}
			if perm := fi.Mode().Perm(); perm != 0o600 && runtime.GOOS != "windows" {
				t.Errorf("backup has mode %o, want 600", perm)
			}
		})
	}
}

// TestBackupThroughSymlink backs up a live store whose path is a symlink. On
// Unix, SQLite keeps the -wal beside the file the link points to. Looking for
// it beside the link would take the store for a closed one and copy it without
// its latest keys.
func TestBackupThroughSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SQLite on Windows keeps the -wal beside the link")
	}
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "wirefan.db")
	s, err := NewSQLite(src)
	if err != nil {
		t.Fatalf("NewSQLite: %v", err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.CreateKey(ctx, "n", "hash"); err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	dir := t.TempDir()
	link, dest := filepath.Join(dir, "link.db"), filepath.Join(dir, "backup.db")
	if err := os.Symlink(src, link); err != nil {
		t.Fatal(err)
	}

	if err := Backup(ctx, link, dest); err != nil {
		t.Fatalf("Backup: %v", err)
	}
	want := Info{SchemaVersion: newestVersion, SupportedVersion: newestVersion, Keys: 1}
	if got, err := Check(ctx, dest); err != nil || got != want {
		t.Errorf("Check(backup) = %+v, %v, want %+v", got, err, want)
	}
}

// TestBackupRefusesExistingDestination proves a backup never replaces a file,
// not even an empty one, which VACUUM INTO by itself would fill.
func TestBackupRefusesExistingDestination(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "wirefan.db")
	makeKeyDatabase(t, src, 3)
	older, empty := filepath.Join(dir, "older.db"), filepath.Join(dir, "empty.db")
	if err := os.WriteFile(older, []byte("an older backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, dest := range []string{older, empty, src} {
		t.Run(filepath.Base(dest), func(t *testing.T) {
			dirBefore, before := dirListing(t, dir), fileBytes(t, dest)
			err := Backup(context.Background(), src, dest)
			if !errors.Is(err, os.ErrExist) || !strings.Contains(err.Error(), dest) {
				t.Errorf("error = %v, want one that says %s exists", err, dest)
			}
			if after := dirListing(t, dir); !slices.Equal(dirBefore, after) {
				t.Errorf("refused backup changed the directory: before %v, after %v", dirBefore, after)
			}
			if !bytes.Equal(before, fileBytes(t, dest)) {
				t.Errorf("refused backup changed %s", dest)
			}
		})
	}
}

// TestBackupRefusesSource proves a file that is no intact key database of a
// version this binary supports is not copied, and that nothing is left beside
// it or where the copy would have been. Some are refused before the copy is
// made and some only when it is, so this also covers deleting a failed copy.
func TestBackupRefusesSource(t *testing.T) {
	for _, tc := range badDatabases {
		t.Run(tc.name, func(t *testing.T) {
			srcDir, destDir := t.TempDir(), t.TempDir()
			src := filepath.Join(srcDir, "wirefan.db")
			tc.make(t, src)
			before := dirListing(t, srcDir)

			err := Backup(context.Background(), src, filepath.Join(destDir, "backup.db"))
			if err == nil {
				t.Fatal("Backup succeeded, want a refusal")
			}
			if !strings.Contains(err.Error(), src) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want the source path and %q in it", err, tc.want)
			}
			if after := dirListing(t, srcDir); !slices.Equal(before, after) {
				t.Errorf("Backup changed the source directory: before %v, after %v", before, after)
			}
			if files := dirListing(t, destDir); len(files) != 0 {
				t.Errorf("refused backup left %v", files)
			}
		})
	}
}

// TestBackupInterrupted proves that a backup stopped by Ctrl-C, which cancels
// the context, leaves no partial copy behind.
func TestBackupInterrupted(t *testing.T) {
	src := filepath.Join(t.TempDir(), "wirefan.db")
	makeKeyDatabase(t, src, 3)
	destDir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Backup(ctx, src, filepath.Join(destDir, "backup.db")); !errors.Is(err, context.Canceled) {
		t.Errorf("Backup = %v, want context.Canceled", err)
	}
	if files := dirListing(t, destDir); len(files) != 0 {
		t.Errorf("interrupted backup left %v", files)
	}
}
