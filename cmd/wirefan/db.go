package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"

	"github.com/EthanY33/wirefan/internal/store"
)

const dbHelp = `Usage:
  wirefan db backup [--db-path FILE] DEST
        Copy the key database to DEST, a new file, and check the copy. The
        server can keep running. FILE is the database to copy (default
        <state-dir>/wirefan.db; state dir is $WIREFAN_STATE_DIR or ./var).
  wirefan db check FILE
        Check that FILE is an intact key database that this version of
        wirefan can open, and print its schema version and number of keys.
        FILE is only read.
`

// errDBUsage ends every error about the arguments themselves.
var errDBUsage = errors.New("see wirefan db --help")

// dbCommand runs `wirefan db` with the arguments after it and returns the exit
// status: 0 if it did what was asked, 1 if not.
func dbCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	err := runDB(ctx, args, stdout)
	if errors.Is(err, flag.ErrHelp) {
		_, err = fmt.Fprint(stdout, dbHelp)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "wirefan db:", err)
		return 1
	}
	return 0
}

func runDB(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("missing command; %w", errDBUsage)
	}
	switch args[0] {
	case "backup":
		return dbBackup(ctx, args[1:])
	case "check":
		return dbCheck(ctx, args[1:], stdout)
	case "help", "-h", "-help", "--help":
		return flag.ErrHelp
	default:
		return fmt.Errorf("unknown command %q; %w", args[0], errDBUsage)
	}
}

// dbBackup prints nothing when it works, like cp. A script that goes on to
// stream the copy over ssh would get a message as part of the file.
func dbBackup(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("wirefan db backup", flag.ContinueOnError)
	dbPath := fs.String("db-path", "", "")
	dest, err := oneArg(fs, args, "DEST")
	if err != nil {
		return err
	}
	if *dbPath == "" {
		*dbPath = defaultDBPath()
	}
	src, err := filepath.Abs(*dbPath)
	if err != nil {
		return err
	}
	dest, err = filepath.Abs(dest)
	if err != nil {
		return err
	}
	return store.Backup(ctx, src, dest)
}

func dbCheck(ctx context.Context, args []string, stdout io.Writer) error {
	file, err := oneArg(flag.NewFlagSet("wirefan db check", flag.ContinueOnError), args, "FILE")
	if err != nil {
		return err
	}
	path, err := filepath.Abs(file)
	if err != nil {
		return err
	}
	info, err := store.Check(ctx, path)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "%s: ok\nschema version: %d\nnewest supported by this binary: %d\nkeys: %d\n",
		file, info.SchemaVersion, info.SupportedVersion, info.Keys)
	return err
}

// oneArg parses args with fs and returns the one argument that has to follow
// the flags. name is what dbHelp calls it.
func oneArg(fs *flag.FlagSet, args []string, name string) (string, error) {
	fs.SetOutput(io.Discard) // dbCommand prints the error, or dbHelp
	if err := fs.Parse(args); err != nil {
		return "", fmt.Errorf("%w; %w", err, errDBUsage)
	}
	if fs.NArg() == 0 {
		return "", fmt.Errorf("missing %s; %w", name, errDBUsage)
	}
	if fs.NArg() > 1 {
		return "", fmt.Errorf("unexpected argument %q: flags go before %s and nothing goes after it; %w", fs.Arg(1), name, errDBUsage)
	}
	return fs.Arg(0), nil
}
