package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

const keysHelp = `Usage:
  wirefan keys create [flags] --name NAME
        Create an API key and print its id and its secret. The secret cannot
        be shown again.
  wirefan keys list [flags]
        List all keys, oldest first, without their secrets.
  wirefan keys revoke [flags] ID
        Revoke a key for good and close the connections that use it.

These commands ask a running server. Their flags go before ID:
  --admin-addr ADDR  the server's admin listener (default 127.0.0.1:6060)
  --state-dir DIR    the server's state directory, which holds the admin token
                     (default $WIREFAN_STATE_DIR or ./var)
  --json             print the server's JSON answer (create and list only)

If WIREFAN_ADMIN_TOKEN is set, it is used instead of the token in the state
directory. The server does the same.
`

// keysCommand runs `wirefan keys` with the arguments after it and returns the
// exit status: 0 if it did what was asked, 1 if not. It is a client of the
// admin API and never opens the key database: only the running server can
// close the connections of a key it revokes.
func keysCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return finish("keys", keysHelp, runKeys(ctx, args, stdout, stderr), stdout, stderr)
}

func runKeys(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return usagef("missing command")
	}
	switch args[0] {
	case "create":
		return keysCreate(ctx, args[1:], stdout, stderr)
	case "list":
		return keysList(ctx, args[1:], stdout)
	case "revoke":
		return keysRevoke(ctx, args[1:], stdout)
	case "help", "-h", "-help", "--help":
		return flag.ErrHelp
	default:
		return usagef("unknown command %q", args[0])
	}
}

func keysCreate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, admin := adminFlags()
	name := fs.String("name", "", "")
	asJSON := fs.Bool("json", false, "")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	if *name == "" {
		return usagef("missing --name")
	}
	body, err := json.Marshal(map[string]string{"name": *name})
	if err != nil {
		return err
	}
	out, err := admin.call(ctx, http.MethodPost, "/v1/keys", body, http.StatusCreated)
	if err != nil {
		return err
	}
	var key struct{ ID, Secret string }
	if err := json.Unmarshal(out, &key); err != nil {
		return fmt.Errorf("read the new key: %w", err)
	}
	if !*asJSON {
		out = fmt.Appendf(nil, "id      %s\nsecret  %s\n", key.ID, key.Secret)
	}
	if _, err := stdout.Write(out); err != nil {
		return fmt.Errorf("key %s was created, but its secret could not be printed, so revoke it: %w", key.ID, err)
	}
	_, _ = fmt.Fprintln(stderr, "The secret is shown only this once. Store it now.")
	return nil
}

func keysList(ctx context.Context, args []string, stdout io.Writer) error {
	fs, admin := adminFlags()
	asJSON := fs.Bool("json", false, "")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	out, err := admin.call(ctx, http.MethodGet, "/v1/keys", nil, http.StatusOK)
	if err != nil {
		return err
	}
	if !*asJSON {
		if out, err = keyTable(out); err != nil {
			return fmt.Errorf("read the list of keys: %w", err)
		}
	}
	_, err = stdout.Write(out)
	return err
}

func keysRevoke(ctx context.Context, args []string, stdout io.Writer) error {
	fs, admin := adminFlags()
	rest, err := parseArgs(fs, args, "ID")
	if err != nil {
		return err
	}
	if _, err := admin.call(ctx, http.MethodDelete, "/v1/keys/"+url.PathEscape(rest[0]), nil, http.StatusNoContent); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "revoked")
	return err
}

// keyTable lays out the answer of GET /v1/keys for reading. The server sends
// the keys in no particular order. An id starts with the time the key was
// made, so sorting by id puts the oldest first.
func keyTable(answer []byte) ([]byte, error) {
	type key struct {
		ID, Name  string
		CreatedAt time.Time  `json:"created_at"`
		RevokedAt *time.Time `json:"revoked_at"`
	}
	var keys []key
	if err := json.Unmarshal(answer, &keys); err != nil {
		return nil, err
	}
	slices.SortFunc(keys, func(a, b key) int { return strings.Compare(a.ID, b.ID) })

	var table bytes.Buffer
	w := tabwriter.NewWriter(&table, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ID\tNAME\tCREATED\tREVOKED")
	for _, k := range keys {
		// A key can be named anything, and a tab, a line break or an escape
		// sequence would garble the table.
		name := k.Name
		if quoted := strconv.Quote(name); quoted != `"`+name+`"` {
			name = quoted
		}
		revoked := "-"
		if k.RevokedAt != nil {
			revoked = k.RevokedAt.UTC().Format(time.RFC3339)
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", k.ID, name, k.CreatedAt.UTC().Format(time.RFC3339), revoked)
	}
	if err := w.Flush(); err != nil {
		return nil, err
	}
	return table.Bytes(), nil
}

// adminClient calls the admin API of a running server.
type adminClient struct {
	addr     string
	stateDir string // where the server keeps admin.token
}

// adminFlags returns a flag set with the flags all `wirefan keys` commands
// take, and the client they set up.
func adminFlags() (*flag.FlagSet, *adminClient) {
	var c adminClient
	fs := flag.NewFlagSet("wirefan keys", flag.ContinueOnError)
	fs.StringVar(&c.addr, "admin-addr", "127.0.0.1:6060", "")
	fs.StringVar(&c.stateDir, "state-dir", stateDirPath(), "")
	return fs, &c
}

// call sends a request with the admin token and returns the body of the
// answer. Every status but want is an error.
func (c *adminClient) call(ctx context.Context, method, path string, body []byte, want int) ([]byte, error) {
	if _, _, err := net.SplitHostPort(c.addr); err != nil {
		return nil, usagef("--admin-addr: %w", err)
	}
	stateDir, err := filepath.Abs(c.stateDir)
	if err != nil {
		return nil, err
	}
	token, source, err := findAdminToken(stateDir)
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, fmt.Errorf("no admin token: WIREFAN_ADMIN_TOKEN is not set and there is none in %s; name the server's state directory with --state-dir", source)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+c.addr+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	// A Transport of its own uses no proxy. The default one would send the
	// token to $HTTP_PROXY when addr is not a loopback address.
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{}}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("%s: the server does not accept the admin token from %s; it uses the WIREFAN_ADMIN_TOKEN it was started with, or else admin.token in its state directory", resp.Status, source)
	}
	if resp.StatusCode != want {
		return nil, fmt.Errorf("%s %s: %s: %s", method, req.URL, resp.Status, bytes.TrimSpace(answer))
	}
	return answer, nil
}
