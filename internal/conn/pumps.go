package conn

import (
	"context"
	"errors"
	"time"

	"github.com/coder/websocket"
)

// overdue reports whether a library call failed because its time was up. That is
// the deadline of ctx, whatever error the library made of it, or the 5 s the
// library itself gives every control frame, which only the error shows.
func overdue(ctx context.Context, err error) bool {
	return err != nil && (errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded))
}

func (c *Conn) writePump(ctx context.Context) error {
	// Read the timer vars once so a test that shortens them cannot race a pump
	// that is already running.
	interval, wait, deadline := pingInterval, pongWait, writeDeadline
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Ping blocks until readPump's Read sees the pong, so its pongWait
	// context bounds both the write and the peer's round trip. It runs in
	// its own goroutine: called from this loop it kept the loop off c.send
	// for the whole round trip, and a peer that read every frame but took
	// a moment to answer a ping had its queue fill and was closed as a slow
	// consumer. At most one ping is in flight (pinging), and pong carries
	// its result. The goroutine never outlives writePump: the deferred func
	// cancels the ping and waits for it.
	pingCtx, stopPing := context.WithCancel(ctx)
	pong := make(chan error, 1)
	pinging := false
	defer func() {
		stopPing()
		if pinging {
			<-pong
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg, ok := <-c.send.ch:
			if !ok {
				return c.ws.Close(websocket.StatusNormalClosure, "")
			}
			c.send.release(msg)
			wctx, cancel := context.WithTimeout(ctx, deadline)
			err := c.ws.Write(wctx, websocket.MessageText, msg)
			cancel()
			if err != nil {
				if overdue(wctx, err) {
					c.setCloseCause("write_timeout")
				}
				return err
			}
		case <-ticker.C:
			if pinging {
				// The last ping is still waiting for its pong (only when
				// pingInterval is shorter than pongWait). Its own deadline
				// decides the conn; a second ping would add nothing.
				continue
			}
			pinging = true
			running := make(chan struct{})
			go func() {
				pctx, cancel := context.WithTimeout(pingCtx, wait)
				defer cancel()
				close(running)
				err := c.ws.Ping(pctx)
				if overdue(pctx, err) {
					c.setCloseCause("liveness")
				}
				pong <- err
			}()
			// Wait for the goroutine, so that the ping goes out before the next
			// message. The library gives a ping 5 s to be sent, and behind a message
			// it waits as long as the client takes to read that one, up to
			// writeDeadline. A client that was reading all the time then lost its
			// conn for not answering a ping it was never sent.
			<-running
		case err := <-pong:
			pinging = false
			if err != nil {
				return err
			}
		}
	}
}

// readPump reads on the Run context with no per-Read timeout; liveness is
// writePump's job (see pingInterval). Pongs are consumed inside Read, which
// is what lets writePump's Ping return. Errors are returned as-is: Run owns
// tearing the socket down once both pumps are done. (A canceled ctx has
// already made coder/websocket close the socket under the in-flight Read,
// so the GoingAway Close that used to live here never reached the peer.)
// Binary frames are refused with BAD_FRAME and never reach handle: the
// transport is text-only (docs/PROTOCOL.md §2).
func (c *Conn) readPump(ctx context.Context) error {
	c.ws.SetReadLimit(int64(c.limits.MaxFrameBytes))
	for {
		typ, raw, err := c.ws.Read(ctx)
		if err != nil {
			switch {
			case errors.Is(err, websocket.ErrMessageTooBig):
				c.setCloseCause("message_too_big")
			case overdue(ctx, err):
				// Read itself has no deadline. What ran out is the time to answer
				// a ping from a client that has stopped taking data.
				c.setCloseCause("write_timeout")
			}
			return err
		}
		if typ == websocket.MessageBinary {
			c.sendError("BAD_FRAME", "binary frames are not supported")
			continue
		}
		c.handle(ctx, raw)
	}
}
