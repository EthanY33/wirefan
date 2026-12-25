package conn

import (
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/EthanY33/wirefan/internal/metrics"
)

func TestPolicyDisconnect(t *testing.T) {
	p := PolicyDisconnect{}
	sent := false
	err := p.Apply(&sendQueue{ch: make(chan []byte)}, []byte("x"), func() { sent = true })
	if err != ErrSlowConsumer {
		t.Fatalf("want ErrSlowConsumer, got %v", err)
	}
	if sent {
		t.Fatal("disconnect should not send")
	}
}

func TestPolicyDropOldest(t *testing.T) {
	q := &sendQueue{ch: make(chan []byte, 1)}
	q.offer([]byte("a"))
	p := PolicyDropOldest{}
	if err := p.Apply(q, []byte("b"), nil); err != nil {
		t.Fatal(err)
	}
	if got := <-q.ch; string(got) != "b" {
		t.Fatalf("expected b, got %s", got)
	}
}

// TestPolicyDropOldestNeverBlocks is the G10 regression. After evicting the
// oldest message the buffer can still be full: sendAck and sendError write to
// c.send without taking sendMu and can take the freed slot. The retry used to
// be a blocking send, so Conn.Send stalled while holding sendMu (forever,
// once writePump had exited). An unbuffered channel is a buffer that stays
// full after any eviction; Apply must drop the message and return.
func TestPolicyDropOldestNeverBlocks(t *testing.T) {
	done := make(chan error, 1)
	go func() { done <- PolicyDropOldest{}.Apply(&sendQueue{ch: make(chan []byte)}, []byte("x"), nil) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("want nil, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Apply blocked on a buffer that stayed full after eviction")
	}
}

func TestPolicyDropNewest(t *testing.T) {
	q := &sendQueue{ch: make(chan []byte, 1)}
	q.offer([]byte("a"))
	p := PolicyDropNewest{}
	if err := p.Apply(q, []byte("b"), nil); err != nil {
		t.Fatal(err)
	}
	if got := <-q.ch; string(got) != "a" {
		t.Fatalf("expected a, got %s", got)
	}
}

// TestPolicyCountsDrops: a drop policy tells the client nothing, so the counter
// is the only trace of a message it lost. Each one is counted once, under the
// policy that dropped it, and only PolicyDisconnect asks Run to close the conn.
func TestPolicyCountsDrops(t *testing.T) {
	msg := make([]byte, 16<<10)
	empty := func() *sendQueue { return newSendQueueSize(1) }
	full := func() *sendQueue {
		q := newSendQueueSize(1)
		q.offer([]byte("a"))
		return q
	}
	// Full by its byte bound, and still full for msg without its oldest frame,
	// which is 1 byte: 127 frames of 8 KiB leave 8 KiB.
	fullOfBytes := func() *sendQueue {
		q := newSendQueue()
		q.offer([]byte("a"))
		for q.offer(make([]byte, 8<<10)) {
		}
		return q
	}
	for _, tc := range []struct {
		name   string
		queue  func() *sendQueue
		policy Policy
		reason string
		drops  float64
		left   int // frames in the queue afterwards
	}{
		{"disconnect, room left", empty, PolicyDisconnect{}, "slow_consumer", 0, 1},
		{"drop-oldest, room left", empty, PolicyDropOldest{}, "drop_oldest", 0, 1},
		{"drop-newest, room left", empty, PolicyDropNewest{}, "drop_newest", 0, 1},
		{"disconnect, full", full, PolicyDisconnect{}, "slow_consumer", 1, 1},
		{"drop-oldest, full", full, PolicyDropOldest{}, "drop_oldest", 1, 1},
		{"drop-newest, full", full, PolicyDropNewest{}, "drop_newest", 1, 1},
		{"disconnect, still full after an eviction", fullOfBytes, PolicyDisconnect{}, "slow_consumer", 1, 128},
		{"drop-oldest, still full after an eviction", fullOfBytes, PolicyDropOldest{}, "drop_oldest", 2, 127},
		{"drop-newest, still full after an eviction", fullOfBytes, PolicyDropNewest{}, "drop_newest", 1, 128},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Conn{send: tc.queue(), policy: tc.policy, closeReq: make(chan struct{}, 1)}
			var err error
			got := raised(t, metrics.Dropped, func() { err = c.Send(msg) })
			want := map[string]float64{}
			if tc.drops != 0 {
				want["reason="+tc.reason] = tc.drops
			}
			if !maps.Equal(got, want) {
				t.Errorf("the send raised %v, want %v", got, want)
			}
			if n := len(c.send.ch); n != tc.left {
				t.Errorf("%d frames are queued afterwards, want %d", n, tc.left)
			}
			closes := tc.reason == "slow_consumer" && tc.drops != 0
			if errors.Is(err, ErrSlowConsumer) != closes || (len(c.closeReq) == 1) != closes {
				t.Errorf("Send returned %v and asked Run to close the conn %d times, want a close: %v", err, len(c.closeReq), closes)
			}
		})
	}
}
