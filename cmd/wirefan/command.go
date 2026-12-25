package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
)

// usageError is a mistake in the arguments of a command. finish adds where the
// help is.
type usageError struct{ error }

func (e usageError) Unwrap() error { return e.error }

func usagef(format string, args ...any) error {
	return usageError{fmt.Errorf(format, args...)}
}

// finish reports how `wirefan <name>` ended and returns its exit status: 0 if
// it did what was asked, 1 if not. Asking for the help is not a failure.
func finish(name, help string, err error, stdout, stderr io.Writer) int {
	if errors.Is(err, flag.ErrHelp) {
		_, err = fmt.Fprint(stdout, help)
	}
	if err == nil {
		return 0
	}
	hint := ""
	if errors.As(err, new(usageError)) {
		hint = "; see wirefan " + name + " --help"
	}
	_, _ = fmt.Fprintf(stderr, "wirefan %s: %v%s\n", name, err, hint)
	return 1
}

// parseArgs parses args with fs and returns the arguments after the flags.
// There has to be exactly one for each of names, which are what the help calls
// them. An empty argument counts as missing: it is what an unset shell variable
// leaves behind.
func parseArgs(fs *flag.FlagSet, args []string, names ...string) ([]string, error) {
	fs.SetOutput(io.Discard) // finish prints the error, or the help
	if err := fs.Parse(args); err != nil {
		return nil, usageError{err}
	}
	for i, name := range names {
		if fs.Arg(i) == "" {
			return nil, usagef("missing %s", name)
		}
	}
	if extra := fs.Arg(len(names)); fs.NArg() > len(names) {
		if len(names) > 0 && strings.HasPrefix(extra, "-") {
			return nil, usagef("unexpected argument %q: flags go before %s", extra, names[0])
		}
		return nil, usagef("unexpected argument %q", extra)
	}
	return fs.Args(), nil
}
