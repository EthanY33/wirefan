package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/EthanY33/wirefan/internal/conn"
	"github.com/coder/websocket"
)

const tailHelp = `Usage:
  wirefan tail [flags] --key ID CHANNEL
        Print every event on a channel, one JSON object per line, until Ctrl-C.
        If the server closes the connection, say why and exit with status 1.
` + channelHelp

const publishHelp = `Usage:
  wirefan publish [flags] --key ID CHANNEL JSON
        Send a message to everyone who is subscribed to a channel, and print
        the event they get. If the server refuses the message, say why and
        exit with status 1. The message is any JSON, such as '{"n":2}' or
        '"hello"'. If it is -, read it from standard input.
` + channelHelp

const channelHelp = `
The flags go before CHANNEL:
  --key ID   the id of an API key
  --url URL  the server (default ws://127.0.0.1:8080)

A private- or presence- channel also needs the secret of the key, in the
environment variable WIREFAN_KEY_SECRET.
`

// maxEventBytes is the largest frame the commands read. The WebSocket library
// stops at 32 KiB on its own, but the server takes messages of 64 KiB, or of up
// to 1 MiB with --max-frame-bytes, and an event is a little longer than the
// message it carries. The rest is headroom.
const maxEventBytes = 2 << 20

// echoWait is how long `wirefan publish` waits for its message to come back.
// Tests shorten it.
var echoWait = 10 * time.Second

// tailCommand runs `wirefan tail` with the arguments after it and returns the
// exit status: 0 after Ctrl-C, 1 if anything else ended it.
func tailCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	err := tail(ctx, args, stdout, stderr)
	if ctx.Err() != nil {
		err = nil // Ctrl-C is how it is meant to end
	}
	return finish("tail", tailHelp, err, stdout, stderr)
}

func tail(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	c, _, err := newChannelClient(args, "CHANNEL")
	if err != nil {
		return err
	}
	ws, err := c.join(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = ws.Close(websocket.StatusNormalClosure, "") }()
	for {
		typ, raw, err := nextFrame(ctx, ws)
		if err != nil {
			return err
		}
		switch typ {
		case "subscribed":
			_, _ = fmt.Fprintf(stderr, "subscribed to %s\n", c.channel)
		case "event": // the first ones can overtake "subscribed"
			if err := printLine(stdout, raw); err != nil {
				return err
			}
		}
	}
}

// publishCommand runs `wirefan publish` with the arguments after it and
// returns the exit status: 0 if the message went out to the subscribers, 1 if
// not.
func publishCommand(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return finish("publish", publishHelp, publish(ctx, args, stdin, stdout), stdout, stderr)
}

func publish(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	c, rest, err := newChannelClient(args, "CHANNEL", "JSON")
	if err != nil {
		return err
	}
	data, err := readMessage(ctx, rest[1], stdin)
	if err != nil {
		return err
	}
	ws, err := c.join(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = ws.Close(websocket.StatusNormalClosure, "") }()

	// A server up to 1.0.2 confirms no publish on a WebSocket. But every server
	// sends the event to every subscriber, and this connection is one, so seeing
	// it come back proves that the message went through.
	ctx, cancel := context.WithTimeoutCause(ctx, echoWait, fmt.Errorf("the message did not come back within %s", echoWait))
	defer cancel()
	if err := sendFrame(ctx, ws, map[string]any{"type": "publish", "channel": c.channel, "data": data}); err != nil {
		return err
	}
	for {
		typ, raw, err := nextFrame(ctx, ws)
		if err != nil {
			return err
		}
		var event struct{ Data json.RawMessage }
		if typ == "event" && json.Unmarshal(raw, &event) == nil && bytes.Equal(event.Data, data) {
			return printLine(stdout, raw)
		}
	}
}

// readMessage returns the JSON to publish: arg, or what stdin holds if arg is
// "-". It is compact, because the server makes it so on the way.
func readMessage(ctx context.Context, arg string, stdin io.Reader) (json.RawMessage, error) {
	data := []byte(arg)
	if arg == "-" {
		// Ctrl-C ends ctx, but not a read that waits for somebody to type.
		done := make(chan error, 1)
		go func() {
			var err error
			data, err = io.ReadAll(stdin)
			done <- err
		}()
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case err := <-done:
			if err != nil {
				return nil, fmt.Errorf("read the message: %w", err)
			}
		}
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, data); err != nil {
		return nil, usagef("the message is not JSON: %w", err)
	}
	return compact.Bytes(), nil
}

// printLine prints a frame, which has no line breaks in it, as one line. A JSON
// string can hold U+007F to U+009F as they are. Some terminals take these for
// commands, and anybody with the id of a key can publish them, so they are
// printed as escapes. To JSON that is the same.
func printLine(w io.Writer, raw []byte) error {
	line := make([]byte, 0, len(raw)+1)
	for _, r := range string(raw) {
		if r >= 0x7f && r <= 0x9f {
			line = fmt.Appendf(line, `\u%04x`, r)
		} else {
			line = utf8.AppendRune(line, r)
		}
	}
	_, err := w.Write(append(line, '\n'))
	return err
}

// channelClient is a client for one channel. It uses the public API, as a
// browser does.
type channelClient struct {
	server  *url.URL
	key     string
	secret  string // of key, for a channel that needs a token
	channel string
}

// newChannelClient parses the arguments of `wirefan tail` or `wirefan
// publish`. It returns those after the flags as parseArgs does, the channel
// being the first. All that can be wrong with them is found here, before
// anything is sent.
func newChannelClient(args []string, names ...string) (*channelClient, []string, error) {
	fs := flag.NewFlagSet("wirefan", flag.ContinueOnError)
	address := fs.String("url", "ws://127.0.0.1:8080", "")
	key := fs.String("key", "", "")
	rest, err := parseArgs(fs, args, names...)
	if err != nil {
		return nil, nil, err
	}
	if *key == "" {
		return nil, nil, usagef("missing --key")
	}
	c := &channelClient{key: *key, channel: rest[0], secret: os.Getenv("WIREFAN_KEY_SECRET")}
	if c.server, err = serverURL(*address); err != nil {
		return nil, nil, err
	}
	if err := conn.ValidateChannelName(c.channel); err != nil {
		return nil, nil, usageError{err}
	}
	if conn.ChannelRequiresAuth(c.channel) && c.secret == "" {
		return nil, nil, fmt.Errorf("only a signed token gives access to %s: set WIREFAN_KEY_SECRET to the secret of the key", c.channel)
	}
	return c, rest, nil
}

// serverURL parses the value of --url. A WebSocket starts as an HTTP request
// to the same place, so the result is always http or https.
func serverURL(address string) (*url.URL, error) {
	u, err := url.Parse(address)
	if err == nil && u.Host != "" {
		switch u.Scheme {
		case "ws":
			u.Scheme = "http"
		case "wss":
			u.Scheme = "https"
		}
		if u.Scheme == "http" || u.Scheme == "https" {
			return u, nil
		}
	}
	return nil, usagef("--url has to look like ws://127.0.0.1:8080 or wss://wirefan.example.com")
}

// join connects to the server and asks to be subscribed to the channel. It
// does not wait for the answer, which is one of the next frames: the server
// handles the frames of a connection in order, and on a busy channel it sends
// events before the answer, or drops the answer when the queue is full.
func (c *channelClient) join(ctx context.Context) (*websocket.Conn, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, replyWait, fmt.Errorf("%s did not answer within %s", c.server.Host, replyWait))
	defer cancel()
	u := c.server.JoinPath("v1/connect")
	u.RawQuery = url.Values{"key": {c.key}}.Encode()
	ws, resp, err := websocket.Dial(ctx, u.String(), nil)
	if errors.Is(err, websocket.ErrBadStatus) {
		body, _ := io.ReadAll(resp.Body)
		return nil, refused(resp, body)
	}
	if err != nil {
		return nil, cause(ctx, err)
	}
	ws.SetReadLimit(maxEventBytes)
	if err := c.subscribe(ctx, ws); err != nil {
		_ = ws.CloseNow()
		return nil, err
	}
	return ws, nil
}

func (c *channelClient) subscribe(ctx context.Context, ws *websocket.Conn) error {
	typ, raw, err := nextFrame(ctx, ws)
	if err != nil {
		return err
	}
	var hello struct {
		SocketID string `json:"socket_id"`
		Version  string `json:"version"`
	}
	if json.Unmarshal(raw, &hello) != nil || typ != "connected" || hello.Version != "v1" {
		return fmt.Errorf("%s does not speak protocol v1: its first frame is %.200q", c.server.Host, raw)
	}
	frame := map[string]string{"type": "subscribe", "channel": c.channel}
	if conn.ChannelRequiresAuth(c.channel) {
		if frame["token"], err = c.token(ctx, hello.SocketID); err != nil {
			return fmt.Errorf("sign with WIREFAN_KEY_SECRET: %w", cause(ctx, err))
		}
	}
	return sendFrame(ctx, ws, frame)
}

// token gets a token for the channel that is good for the connection with this
// socket id only.
func (c *channelClient) token(ctx context.Context, socketID string) (string, error) {
	body, err := json.Marshal(map[string]string{"socket_id": socketID, "channel": c.channel})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.server.JoinPath("v1/auth/sign").String(), bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	resp, answer, err := call(http.DefaultClient, req, c.key+":"+c.secret)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", refused(resp, answer)
	}
	var signed struct{ Token string }
	err = json.Unmarshal(answer, &signed)
	return signed.Token, err
}

// sendFrame sends a frame. It leaves <, > and & in a message as they are, so
// that the event has the same data.
func sendFrame(ctx context.Context, ws *websocket.Conn, frame any) error {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(frame); err != nil {
		return err
	}
	if err := ws.Write(ctx, websocket.MessageText, b.Bytes()); err != nil {
		return cause(ctx, fmt.Errorf("lost the connection while sending %d bytes: %w", b.Len(), err))
	}
	return nil
}

// nextFrame reads the next frame and its type. An error frame is an error, and
// so is the end of the connection.
func nextFrame(ctx context.Context, ws *websocket.Conn) (typ string, raw []byte, err error) {
	_, raw, err = ws.Read(ctx)
	var closed websocket.CloseError
	if errors.As(err, &closed) {
		return "", nil, errors.New(strings.TrimSpace(fmt.Sprintf("the server closed the connection: %d %s", closed.Code, closed.Reason)))
	}
	if err != nil {
		return "", nil, cause(ctx, fmt.Errorf("lost the connection: %w", err))
	}
	var frame struct{ Type string }
	if err := json.Unmarshal(raw, &frame); err != nil {
		return "", nil, fmt.Errorf("the server sent %.200q, which is not a frame: %w", raw, err)
	}
	if frame.Type == "error" {
		var refusal struct{ Code, Message string }
		_ = json.Unmarshal(raw, &refusal)
		return "", nil, fmt.Errorf("%s: %s", refusal.Code, refusal.Message)
	}
	return frame.Type, raw, nil
}

// cause returns the reason why ctx ended if it did, and err if not. Libraries
// only say that it ended, which would not tell Ctrl-C from a slow server.
func cause(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}
