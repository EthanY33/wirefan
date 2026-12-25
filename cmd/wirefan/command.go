package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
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
	if fs.NArg() > len(names) {
		late := slices.IndexFunc(fs.Args(), func(arg string) bool { return strings.HasPrefix(arg, "-") && arg != "-" })
		if len(names) > 0 && late >= 0 {
			return nil, usagef("unexpected argument %q: flags go before %s", fs.Arg(late), names[0])
		}
		return nil, usagef("unexpected argument %q", fs.Arg(len(names)))
	}
	return fs.Args(), nil
}

// replyWait is how long a command waits for a server to answer. Tests shorten
// it.
var replyWait = 10 * time.Second

// call sends req with a bearer token and returns the answer and its body.
func call(client *http.Client, req *http.Request, bearer string) (*http.Response, []byte, error) {
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return resp, body, err
}

// refused is the error for an answer with a status that does not mean success.
func refused(resp *http.Response, body []byte) error {
	reason := resp.Status
	if body = bytes.TrimSpace(body); len(body) > 0 {
		reason += ": " + string(body)
	}
	return fmt.Errorf("%s %s: %s", resp.Request.Method, resp.Request.URL.Redacted(), reason)
}
