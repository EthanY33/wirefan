package conn

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/EthanY33/wirefan/internal/auth"
	"github.com/EthanY33/wirefan/internal/fanout"
	"github.com/EthanY33/wirefan/internal/hub"
	"github.com/EthanY33/wirefan/internal/metrics"
	"github.com/EthanY33/wirefan/internal/ratelimit"
	"github.com/EthanY33/wirefan/internal/registry"
	"github.com/coder/websocket"
	"golang.org/x/time/rate"
)

const protocolVersion = "v1"

// Send queue bounds (sendQueue). A frame is queued while there is a slot free
// for it and the queue, with the new frame, holds at most sendQueueMaxBytes or,
// once sendUnmeteredFrames frames are in it, at most sendQueueBytes.
const (
	// sendChanSize is how many frames the queue holds, unless a higher burst
	// makes it longer (Limits.sendQueueSlots). Keep it above the largest
	// burst the rate limiters admit: an event for every request of the per-key
	// burst (defaultKeyBurst), and a "published" frame for every publish of the
	// conn's own burst (defaultConnPublishBurst). Every conn on a key draws on
	// the per-key bucket, so the per-conn bursts below cannot exceed it between
	// them. readPump handles a burst that is already in its socket buffer in one
	// run, so on one CPU every frame of it would be queued before a subscriber's
	// writePump got a turn; at 64 slots a 100-frame burst closed subscribers
	// that were reading normally. Publish therefore also yields after each
	// event, so writePumps drain between the frames of a burst, as far as each
	// peer's socket takes the data.
	// Each slot costs 24 bytes per conn whether it is used or not.
	sendChanSize = 320

	// sendQueueBytes is the byte bound: room for 256 frames of 4 KiB.
	// Without it the larger frame bound would let one conn queue 320
	// frames of the 64 KiB inbound cap, about 20 MiB.
	sendQueueBytes = 1 << 20

	// sendUnmeteredFrames is how many frames the queue takes before
	// sendQueueBytes applies. It is the old frame bound, kept so that nothing
	// that fitted before is refused now.
	// The most a conn can have queued is therefore what it was before: 64
	// frames of the 64 KiB inbound cap, about 4 MiB.
	sendUnmeteredFrames = 64

	// sendQueueMaxBytes bounds those first frames as well, for a server that
	// accepts larger messages (Limits.MaxFrameBytes). Without it 64 events of
	// 1 MiB could wait for one conn. At the default limits nothing can reach
	// it: the count is then at most 65 events, the 64 in the queue and one that
	// writePump has taken but not subtracted yet, and an event is at most 175
	// bytes larger than the POST /v1/publish body it came in, or 158 bytes larger
	// than the message.
	sendQueueMaxBytes = 66 * (64 << 10)
)

// Keepalive timers. writePump pings every pingInterval and ends the conn when
// the pong is not back within pongWait, so a dead or silent peer is dropped
// within about pingInterval + pongWait. There is deliberately no read
// deadline: coder/websocket handles pongs inside Read, so a pong never
// resets a per-Read timeout, and one would disconnect a healthy idle client
// that answers every ping. Vars rather than consts so tests can shorten them.
var (
	pingInterval = 30 * time.Second
	pongWait     = 10 * time.Second
)

// writeDeadline bounds writing one queued frame to the peer. A frame that takes
// longer ends the conn. A var so tests can shorten it.
var writeDeadline = 10 * time.Second

// dropSocketBuffer is the send buffer Run asks for on the TCP connection when the
// policy drops messages; Linux makes it twice as large. A policy can only drop
// what is still in the send queue. What the kernel has taken goes to the client
// however old it gets, and a ping waits behind it. By default that can be several
// MB, so a client that read less than about 250 KB/s could not answer a ping
// within pongWait and was disconnected, although it never stopped reading.
const dropSocketBuffer = 64 << 10

// closeHandshakeTimeout bounds a server-side close handshake (CloseFrame).
// coder/websocket gives writing the close frame and reading the reply 5 s
// each, but not discarding the rest of a frame the peer stopped sending
// half way: a peer that stalls mid-frame holds that Close, and the socket,
// open for good. A Close still running after this long can only be stuck
// there, so CloseFrame then closes the TCP connection under it. A var so
// tests can shorten it.
var closeHandshakeTimeout = 15 * time.Second

// closeCauses maps the reason text of a server-side close (CloseFrame) to the
// reason wirefan_conn_closed_total counts it under. A text that is missing here
// is counted as "client", so a new server-side close needs a line here and a
// series in internal/metrics/prom.go: realRegister.
var closeCauses = map[string]string{
	"key revoked":   "key_revoked",
	"shutdown":      "shutdown",
	"slow consumer": "slow_consumer",
}

// ErrSlowConsumer is returned by Conn.Send when the send queue refuses the
// frame (see sendQueue.offer). Task 15's backpressure policy hooks here.
var ErrSlowConsumer = errors.New("slow consumer")

type Conn struct {
	ws            *websocket.Conn
	netConn       net.Conn // TCP conn under ws, or nil; see WithNetConn
	closeTimeout  time.Duration
	socketID      string
	apiKeyID      string
	scopes        *auth.Scopes // what the API key may do, nil for everything
	send          *sendQueue
	sendMu        sync.Mutex // serializes Send calls; required for PolicyDropOldest correctness (see Send)
	registry      registry.Registry
	signingSecret string
	replayCache   *auth.ReplayCache
	fanout        fanout.Fanout
	rateLimit     *ratelimit.Limiter // per-API-key bucket; shared across all conns owned by the key
	keyIPLimit    *ratelimit.Limiter // what one client address may use of rateLimit's bucket; nil means no such limit
	keyIPBucket   string             // the bucket in keyIPLimit that this conn's key and client address share
	connRate      *rate.Limiter      // per-conn publish bucket; charged before rateLimit
	controlRate   *rate.Limiter      // per-conn subscribe/unsubscribe bucket; charged before rateLimit
	policy        Policy
	closeReq      chan struct{}
	cancel        context.CancelFunc     // cancels Run's runCtx; see CloseNow
	closeCause    atomic.Pointer[string] // why the conn ended; see setCloseCause
	subs          map[string]*registry.Channel
	subsMu        sync.Mutex
	closed        atomic.Bool
	limits        Limits // with the defaults filled in
}

// Limits are the resource limits an operator can set: parseFlags in
// cmd/wirefan/main.go has a flag for each and says which values it accepts. A
// field that is 0 means its default.
type Limits struct {
	// Requests (publish, subscribe and unsubscribe) per second for one API key,
	// all its conns and POST /v1/publish together, and how many of them may come
	// at once. The bucket itself is Deps.RateLimit; a conn only sizes its send
	// queue by the burst.
	KeyRate, KeyBurst int

	// Publishes per second for one conn, and how many of them may come at once.
	ConnPublishRate, ConnPublishBurst int

	MaxChannelsPerConn       int // channels one conn may be subscribed to
	MaxSubscribersPerChannel int // conns that may be subscribed to one channel
	MaxFrameBytes            int // size of one inbound message, or of a POST /v1/publish body
}

// Defaults of the Limits, and the control rate, which no flag changes.
const (
	defaultMaxChannelsPerConn = 64
	defaultMaxSubsPerChannel  = 10000
	defaultMaxFrameBytes      = 64 << 10

	// Per-API-key rate, shared by all conns on the key and POST /v1/publish.
	// sendChanSize has to stay above this burst and defaultConnPublishBurst
	// together.
	defaultKeyRate  = 100
	defaultKeyBurst = 200

	// Per-conn publish rate. The per-API-key bucket is shared across all
	// conns owned by a key; this layer bounds what a single socket can push,
	// independently of how many other conns the key has open. 50/s with a
	// burst of 100 is generous for legitimate UI clients (a chat app sees
	// far less) and well below what's needed to amplify a 64KB message into
	// a meaningful broadcast DoS at 10k subscribers.
	defaultConnPublishRate  = 50
	defaultConnPublishBurst = 100

	// Per-conn subscribe/unsubscribe rate. Control ops also draw from the
	// shared per-API-key bucket, so without this layer one socket spamming
	// junk unsubscribes could drain the key's budget and lock every other
	// client on the key out. The burst equals the per-conn channel cap, and
	// rises with it (Limits.controlBurst), so a client re-joining a full
	// channel set after a reconnect never trips it; 20/s sustained is far
	// above what a UI changes its subscriptions at and well below the per-key
	// refill, so one socket cannot empty it.
	defaultConnControlRate  = 20
	defaultConnControlBurst = defaultMaxChannelsPerConn
)

// WithDefaults returns l with the default in every field that is 0.
func (l Limits) WithDefaults() Limits {
	return Limits{
		KeyRate:                  cmp.Or(l.KeyRate, defaultKeyRate),
		KeyBurst:                 cmp.Or(l.KeyBurst, defaultKeyBurst),
		ConnPublishRate:          cmp.Or(l.ConnPublishRate, defaultConnPublishRate),
		ConnPublishBurst:         cmp.Or(l.ConnPublishBurst, defaultConnPublishBurst),
		MaxChannelsPerConn:       cmp.Or(l.MaxChannelsPerConn, defaultMaxChannelsPerConn),
		MaxSubscribersPerChannel: cmp.Or(l.MaxSubscribersPerChannel, defaultMaxSubsPerChannel),
		MaxFrameBytes:            cmp.Or(l.MaxFrameBytes, defaultMaxFrameBytes),
	}
}

// sendQueueSlots is how many frames a conn's send queue holds: as many more
// than the largest burst as sendChanSize is above the default one, and never
// fewer than sendChanSize. That is the burst of the key or, if it is more, all
// that one conn may send at once: a request the key refuses gets an answer too,
// and every answer waits in this queue. The conn's own publishes count once
// more, because one with a ref gets a "published" frame besides its event. It is
// not a flag, because a queue shorter than the burst disconnects clients that
// are reading (see sendChanSize).
func (l Limits) sendQueueSlots() int {
	burst := l.ConnPublishBurst + max(l.KeyBurst, l.ConnPublishBurst+l.controlBurst())
	return max(sendChanSize, burst+sendChanSize-(defaultKeyBurst+defaultConnPublishBurst))
}

// controlBurst is how many subscribes and unsubscribes one conn may send at
// once: enough to join as many channels as it may hold.
func (l Limits) controlBurst() int {
	return max(defaultConnControlBurst, l.MaxChannelsPerConn)
}

// APIKeyID implements the hub tracked-conn interface: Hub.CloseKey matches
// conns to a revoked key by it, and Hub.Add refuses a conn by it once its key
// has been revoked.
func (c *Conn) APIKeyID() string { return c.apiKeyID }

// CloseFrame implements the hub tracked-conn interface: Hub.Drain uses it to
// send shutdown closes to all tracked conns, and Hub.CloseKey to close the
// conns of a revoked key. It runs the close handshake and can block for
// several seconds on a peer that never answers. If the handshake is still
// running after closeHandshakeTimeout it closes the TCP connection, which
// ends the handshake.
func (c *Conn) CloseFrame(code websocket.StatusCode, reason string) {
	if cause, ok := closeCauses[reason]; ok {
		c.setCloseCause(cause)
	}
	t := time.AfterFunc(c.closeTimeout, c.closeNetConn)
	defer t.Stop()
	_ = c.ws.Close(code, reason)
}

// CloseNow implements the hub tracked-conn interface: Hub.Drain force-closes
// conns still open when its deadline passes. It cancels runCtx, closes the
// TCP connection and returns at once; Run then finishes its normal teardown.
// Cancelling alone does not always free the socket: coder/websocket closes
// it only under a Read that is waiting on the network, and a CloseFrame
// handshake stuck discarding a half-sent frame owns the read side instead.
// ws.CloseNow would not do either: while a Close handshake is running it
// waits for that handshake rather than interrupting it.
func (c *Conn) CloseNow() {
	c.cancel()
	c.closeNetConn()
}

// closeNetConn closes the TCP connection under ws, when Run was given one.
// coder/websocket then fails whatever read or write it has in flight.
func (c *Conn) closeNetConn() {
	if c.netConn != nil {
		_ = c.netConn.Close()
	}
}

// setCloseCause records why the conn is ending, as a reason of
// wirefan_conn_closed_total. The first cause wins: what fails after it, such as
// the pumps once the socket is closed, only follows from it.
func (c *Conn) setCloseCause(cause string) {
	c.closeCause.CompareAndSwap(nil, &cause)
}

// closeReason returns the recorded cause. Without one the conn ended from the
// client's side: the client closed it, its TCP connection broke or it broke the
// WebSocket protocol. The answer is final once both pumps have returned.
func (c *Conn) closeReason() string {
	if cause := c.closeCause.Load(); cause != nil {
		return *cause
	}
	return "client"
}

// netConnKey is the context key WithNetConn stores the TCP connection under.
type netConnKey struct{}

// WithNetConn returns ctx carrying nc, the TCP connection a request arrived
// on. It has the shape of http.Server.ConnContext, where server.New installs
// it: Run finds the connection under the upgraded WebSocket in its ctx and
// closes it when coder/websocket cannot (see CloseFrame and CloseNow).
// Without it Run still works, but a peer that stalls mid-frame during a
// server-side close handshake keeps its socket open, and a drop policy reaches
// less of what waits for a client (see dropSocketBuffer).
func WithNetConn(ctx context.Context, nc net.Conn) context.Context {
	return context.WithValue(ctx, netConnKey{}, nc)
}

// Deps bundles the long-lived dependencies a Conn needs. All fields except
// Scopes, ReplayCache, KeyIPLimit, IPKey and Limits are required. Scopes are
// those of the API key; nil gives it full access, so leaving them out is not
// safe for a key that has some. ReplayCache may be nil to disable
// subscribe-token replay protection (used by tests; production callers pass a
// process-wide cache so a leaked subscribe token cannot be reused within its
// 5-minute window). KeyIPLimit limits how much of an API key's budget
// (RateLimit) one client address may use; nil means no such limit. IPKey is
// this conn's client address in the form the per-IP connection cap counts by,
// and only KeyIPLimit uses it. RateLimit has to have the KeyRate and KeyBurst of
// Limits, because the send queue is sized by that burst.
type Deps struct {
	Scopes        *auth.Scopes
	Registry      registry.Registry
	SigningSecret string
	ReplayCache   *auth.ReplayCache
	Fanout        fanout.Fanout
	RateLimit     *ratelimit.Limiter
	KeyIPLimit    *ratelimit.Limiter
	IPKey         string
	Policy        Policy
	Hub           *hub.Hub
	Limits        Limits
}

// Run owns the conn for its lifetime. Returns when ctx is canceled or peer disconnects.
func Run(ctx context.Context, ws *websocket.Conn, socketID, apiKeyID string, d Deps) error {
	netConn, _ := ctx.Value(netConnKey{}).(net.Conn)
	limits := d.Limits.WithDefaults()
	c := &Conn{
		ws:            ws,
		netConn:       netConn,
		closeTimeout:  closeHandshakeTimeout,
		socketID:      socketID,
		apiKeyID:      apiKeyID,
		scopes:        d.Scopes,
		send:          newSendQueueSize(limits.sendQueueSlots()),
		registry:      d.Registry,
		signingSecret: d.SigningSecret,
		replayCache:   d.ReplayCache,
		fanout:        d.Fanout,
		rateLimit:     d.RateLimit,
		keyIPLimit:    d.KeyIPLimit,
		keyIPBucket:   apiKeyID + "|" + d.IPKey,
		connRate:      rate.NewLimiter(rate.Limit(limits.ConnPublishRate), limits.ConnPublishBurst),
		controlRate:   rate.NewLimiter(rate.Limit(defaultConnControlRate), limits.controlBurst()),
		policy:        d.Policy,
		closeReq:      make(chan struct{}, 1),
		subs:          map[string]*registry.Channel{},
		limits:        limits,
	}

	switch d.Policy.(type) {
	case PolicyDropOldest, PolicyDropNewest:
		// Only a real socket has this method, not the pipe of a test.
		if nc, ok := netConn.(interface{ SetWriteBuffer(bytes int) error }); ok {
			_ = nc.SetWriteBuffer(dropSocketBuffer)
		}
	}

	// runCtx exists before Hub.Add so a Drain that force-closes this conn
	// the moment it is tracked always has a cancel to call.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.cancel = cancel

	metrics.Connections.Inc()
	defer func() {
		// Count the end before the gauge drops, so that whoever sees the conn
		// gone also finds it counted.
		metrics.ConnClosed.WithLabelValues(c.closeReason()).Inc()
		metrics.Connections.Dec()
	}()

	if ce, ok := d.Hub.Add(c); !ok {
		// Hub.CloseKey ran for this conn's key after the upgrade looked the
		// key up, too late for its sweep to see this conn. Close it the way
		// the sweep would have, before it can do anything.
		c.CloseFrame(ce.Code, ce.Reason)
		return ce
	}
	defer d.Hub.Remove(c)

	hello, _ := json.Marshal(map[string]string{
		"type":      "connected",
		"socket_id": socketID,
		"version":   protocolVersion,
	})
	if !c.send.offer(hello) {
		return ws.Close(websocket.StatusInternalError, "send chan full at start")
	}

	errc := make(chan error, 2)
	go func() { errc <- c.writePump(runCtx) }()
	go func() { errc <- c.readPump(runCtx) }()

	var err error
	select {
	case err = <-errc:
		cancel()
		<-errc // drain the other pump
	case <-c.closeReq:
		err = ErrSlowConsumer
		// Close the ws with 1008 BEFORE cancelling runCtx. If we cancel
		// first, writePump's in-flight c.ws.Write fails mid-frame and
		// coder/websocket tears down the conn with an abnormal-closure
		// code, never delivering the explicit PolicyViolation. Closing
		// first lets the close handshake serialize cleanly with the
		// pumps, and the subsequent cancel just unblocks them so they
		// return their (now-stale) errors.
		c.CloseFrame(websocket.StatusPolicyViolation, "slow consumer")
		cancel()
		<-errc
		<-errc
	}

	// Both pumps have returned, so tear the socket down on every exit path.
	// The oversize-message (1009) path and other pump errors used to return
	// here with the TCP connection still open and nobody reading it. Any
	// close frame is already out by now (written by the library on 1009 and
	// protocol errors, by the peer's handshake, or by the 1008 branch
	// above), so CloseNow only releases the socket, and it is a no-op once
	// a Close has finished. Not Close: its handshake discards the rest of a
	// half-read oversize frame with no deadline, so a peer that claims a
	// huge frame and then stalls would pin this goroutine forever. While a
	// CloseFrame handshake is still running, CloseNow waits for it instead,
	// up to 15 s; closing the TCP connection afterwards means the socket is
	// released whatever state the library was left in.
	_ = ws.CloseNow()
	c.closeNetConn()

	if err != nil {
		slog.Debug("conn closed", "socket_id", socketID, "err", err)
	}

	// Mark closed BEFORE cleaning up subs, so any in-flight Broadcast snapshots
	// that still reference this conn will get ErrSlowConsumer from Send rather
	// than silently enqueueing into a dead chan.
	c.closed.Store(true)

	// Cleanup: unsubscribe from all channels on exit so registry doesn't leak
	// references to a dead conn. We intentionally do NOT delete empty channels
	// from the registry here — see handleUnsubscribe for the TOCTOU rationale.
	c.subsMu.Lock()
	subs := c.subs
	c.subs = nil
	c.subsMu.Unlock()
	for _, ch := range subs {
		hub.Unsubscribe(ch, c)
	}

	return err
}
