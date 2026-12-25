package conn

import "sync/atomic"

// sendQueue is a conn's outbound frame queue: a buffered channel, which keeps
// the frames in FIFO order and lets writePump select on it, plus a count of
// the bytes queued, so the queue is bounded in bytes as well as in frames.
// The frame bound is the size of ch. The others are sendUnmeteredFrames,
// sendQueueBytes and sendQueueMaxBytes (conn.go).
type sendQueue struct {
	ch    chan []byte
	bytes atomic.Int64 // total length of the frames in ch
}

// newSendQueue returns the queue a conn has at the default limits.
func newSendQueue() *sendQueue {
	return newSendQueueSize(sendChanSize)
}

// newSendQueueSize returns a queue that holds up to slots frames.
func newSendQueueSize(slots int) *sendQueue {
	return &sendQueue{ch: make(chan []byte, slots)}
}

// offer queues msg unless that would pass a bound, and reports whether it
// did. It never blocks. The queue refuses a frame when all its slots are
// taken, or when msg would take it past its byte bound: sendQueueMaxBytes,
// and sendQueueBytes once it holds sendUnmeteredFrames or more.
//
// The check and the enqueue are not one atomic step. Conn.Send serializes
// its callers with sendMu, but sendAck and sendErrorFrame offer without it,
// so one ack or error frame (under 1 KiB) can land on top of a bound.
func (q *sendQueue) offer(msg []byte) bool {
	n, bound := int64(len(msg)), int64(sendQueueMaxBytes)
	if len(q.ch) >= sendUnmeteredFrames {
		bound = sendQueueBytes
	}
	if q.bytes.Load()+n > bound {
		return false
	}
	// Count the bytes before the frame is visible to writePump, so the
	// count never runs below what is queued.
	q.bytes.Add(n)
	select {
	case q.ch <- msg:
		return true
	default:
		q.bytes.Add(-n)
		return false
	}
}

// evict drops the oldest queued frame, if there is one, and reports whether
// it did. It never blocks.
func (q *sendQueue) evict() bool {
	select {
	case msg := <-q.ch:
		q.release(msg)
		return true
	default:
		return false
	}
}

// release takes msg's bytes off the count. writePump calls it for every
// frame it receives from ch.
func (q *sendQueue) release(msg []byte) {
	q.bytes.Add(-int64(len(msg)))
}
