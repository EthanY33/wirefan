package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// asMainEnv makes the test binary run main instead of the tests.
const asMainEnv = "WIREFAN_AS_MAIN"

// TestMain lets a test start its own binary as wirefan, to see what a finished
// process leaves behind.
func TestMain(m *testing.M) {
	if os.Getenv(asMainEnv) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// cmdResult is the exit status of a command line and what it printed.
type cmdResult struct {
	exit           int
	stdout, stderr string
}

// runDBCommand runs `wirefan db` with args inside the test.
func runDBCommand(args ...string) cmdResult {
	var stdout, stderr bytes.Buffer
	exit := dbCommand(context.Background(), args, &stdout, &stderr)
	return cmdResult{exit, stdout.String(), stderr.String()}
}

// program is wirefan with args, for the test to run in a process of its own. It
// is killed if it is still running after diskWait or when the test ends.
func program(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), diskWait)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = append(os.Environ(), asMainEnv+"=1")
	return cmd
}

// finished runs cmd to its end. The result has no stdout if the test chose
// where that goes.
func finished(t *testing.T, cmd *exec.Cmd) cmdResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if cmd.Stdout == nil {
		cmd.Stdout = &stdout
	}
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if exit := new(exec.ExitError); !errors.As(err, &exit) {
			t.Fatalf("start wirefan %q: %v", cmd.Args[1:], err)
		}
	}
	return cmdResult{cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()}
}

// runProgram runs wirefan with args in a process of its own.
func runProgram(t *testing.T, args ...string) cmdResult {
	t.Helper()
	return finished(t, program(t, args...))
}

// unreadPipe is an output whose reader is already gone, as after `| true`.
func unreadPipe(t *testing.T) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	t.Cleanup(func() { _ = w.Close() })
	return w
}

// makeDefaultDatabase makes the server create its key database where it does
// without --db-path, puts two keys in it and closes it.
func makeDefaultDatabase(t *testing.T) {
	t.Helper()
	st, err := openStore(appConfig{store: "sqlite"})
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	for _, name := range []string{"one", "two"} {
		if _, err := st.CreateKey(context.Background(), name, "hash"); err != nil {
			t.Fatalf("CreateKey: %v", err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
}

// TestDBCommand backs up the database the server uses by default and checks
// the copy. A backup that worked prints nothing, so that its output can never
// end up in a file somebody streams over ssh.
func TestDBCommand(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WIREFAN_STATE_DIR", filepath.Join(dir, "state"))
	makeDefaultDatabase(t)
	first, second := filepath.Join(dir, "first.db"), filepath.Join(dir, "second.db")

	if got := runDBCommand("backup", first); got != (cmdResult{}) {
		t.Errorf("backup of the default database: %+v, want exit 0 and no output", got)
	}
	if got := runDBCommand("backup", "--db-path", first, second); got != (cmdResult{}) {
		t.Errorf("backup with --db-path: %+v, want exit 0 and no output", got)
	}
	want := cmdResult{stdout: second + ": ok\nschema version: 1\nnewest supported by this binary: 1\nkeys: 2\n"}
	if got := runDBCommand("check", second); got != want {
		t.Errorf("check: %+v, want %+v", got, want)
	}
	if got := runDBCommand("backup", first); got.exit != 1 || got.stdout != "" || !strings.Contains(got.stderr, first) {
		t.Errorf("backup onto a file that exists: %+v, want exit 1 and an error naming it", got)
	}
}

// TestDBCommandUsage covers mistakes in the arguments. Each is an error that
// names the mistake, and only a request for help is a success.
func TestDBCommandUsage(t *testing.T) {
	t.Setenv("WIREFAN_STATE_DIR", t.TempDir())
	for _, tc := range []struct{ args, want string }{
		{"", "missing command"},
		{"restore old.db", `unknown command "restore"`},
		{"backup", "missing DEST"},
		{"backup copy.db --db-path=keys.db", `unexpected argument "--db-path=keys.db"`},
		{"backup --db-path", "db-path"},
		{"check", "missing FILE"},
		{"check one.db two.db", `unexpected argument "two.db"`},
		{"check --db-path=keys.db one.db", "db-path"},
	} {
		got := runDBCommand(strings.Fields(tc.args)...)
		if got.exit != 1 || got.stdout != "" || !strings.Contains(got.stderr, tc.want) || !strings.Contains(got.stderr, "wirefan db --help") {
			t.Errorf("wirefan db %s: %+v, want exit 1 and %q with a pointer to --help on stderr", tc.args, got, tc.want)
		}
	}
	for _, args := range []string{"--help", "-h", "help", "backup --help", "check -h"} {
		if got := runDBCommand(strings.Fields(args)...); got.exit != 0 || got.stdout != dbHelp || got.stderr != "" {
			t.Errorf("wirefan db %s: %+v, want exit 0 and the help on stdout", args, got)
		}
	}
}

// TestDBCommandMissingSource proves that a database that is not there is an
// error naming the path looked at, and that looking creates nothing. The
// server would create the state directory and a new, empty database.
func TestDBCommandMissingSource(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, tc := range []struct{ stateDir, args, want string }{
		{"", "backup copy.db", filepath.Join("var", "wirefan.db")},
		{"state", "backup copy.db", filepath.Join("state", "wirefan.db")},
		{"", "backup --db-path=gone/keys.db copy.db", filepath.Join("gone", "keys.db")},
		{"", "check gone/keys.db", filepath.Join("gone", "keys.db")},
	} {
		t.Setenv("WIREFAN_STATE_DIR", tc.stateDir)
		want, err := filepath.Abs(tc.want)
		if err != nil {
			t.Fatal(err)
		}
		if got := runDBCommand(strings.Fields(tc.args)...); got.exit != 1 || got.stdout != "" || !strings.Contains(got.stderr, want) {
			t.Errorf("wirefan db %s: %+v, want exit 1 and an error naming %s", tc.args, got, want)
		}
		if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
			t.Fatalf("wirefan db %s left %v (%v)", tc.args, left, err)
		}
	}
}

// TestDBCommandFromMain runs the program itself. The commands have to be
// reachable with their exit status, and any other first argument has to go to
// the server's flags as before.
func TestDBCommandFromMain(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WIREFAN_STATE_DIR", dir)
	makeDefaultDatabase(t)

	if got := runProgram(t, "db", "check", filepath.Join(dir, "wirefan.db")); got.exit != 0 || !strings.Contains(got.stdout, "keys: 2\n") {
		t.Errorf("wirefan db check: %+v, want exit 0 and 2 keys", got)
	}
	if got := runProgram(t, "db", "check", filepath.Join(dir, "gone.db")); got.exit != 1 || !strings.Contains(got.stderr, "gone.db") {
		t.Errorf("wirefan db check on a missing file: %+v, want exit 1", got)
	}
	// Nobody reads what this one prints. Unless a program ignores SIGPIPE, Go
	// ends it at that point, without an error or an exit status of its own.
	unread := program(t, "db", "check", filepath.Join(dir, "wirefan.db"))
	unread.Stdout = unreadPipe(t)
	if got := finished(t, unread); got.exit != 1 || !strings.Contains(got.stderr, "wirefan db: write ") {
		t.Errorf("wirefan db check into a closed pipe: %+v, want exit 1 and the error", got)
	}
	if got := runProgram(t, "DB", "check"); got.exit != 1 || !strings.Contains(got.stderr, `unexpected argument \"DB\"`) {
		t.Errorf("wirefan DB check: %+v, want the server's error for a stray argument", got)
	}
	if got := runProgram(t, "--help"); got.exit != 0 || !strings.Contains(got.stderr, "-allowed-origins") || !strings.Contains(got.stderr, "wirefan db") {
		t.Errorf("wirefan --help: %+v, want exit 0, the flags and the commands", got)
	}
}
