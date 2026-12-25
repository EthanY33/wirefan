// Package metrics defines wirefan's Prometheus collectors.
//
// All collectors are package-level singletons so call sites can emit values
// without plumbing a registry through every constructor. Register() must be
// called once during server boot to register them with the default registry;
// it is wrapped in sync.Once so test suites that boot multiple Server
// instances in-process don't trip prometheus.MustRegister's panic-on-dup.
package metrics

import (
	"sync"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// channelSource returns the live channel count. It is a scrape-time callback
// rather than a gauge the registry increments, because channels are created
// lazily on subscribe and reaped asynchronously by the sweep loop, so
// Inc/Dec bookkeeping would drift from the registry it is meant to describe.
// Reading the registry on demand cannot drift. Nil until a server installs a
// source, which is the honest answer for a process that has no registry yet.
var channelSource atomic.Pointer[func() int]

// SetChannelSource installs the callback backing wirefan_channels and
// the "channels" key in SnapshotBasic. Safe to call before or after
// Register: the gauge reads it at scrape time, not at registration.
func SetChannelSource(fn func() int) {
	if fn == nil {
		channelSource.Store(nil)
		return
	}
	channelSource.Store(&fn)
}

// channelCount reports the live channel count, or 0 when no source is set.
func channelCount() float64 {
	if p := channelSource.Load(); p != nil {
		return float64((*p)())
	}
	return 0
}

// Exposition names are frozen at 1.0. Only counters carry the _total
// suffix: the two gauges were named wirefan_connections_total and
// wirefan_channels_total before 1.0, which reads as a counter to PromQL and
// makes rate() over them look meaningful. The Go identifiers and the
// _wirefan-stats keys did not change with the rename.
var (
	Connections = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "wirefan_connections",
		Help: "Open WebSocket connections.",
	})
	Published = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "wirefan_messages_published_total",
		Help: "Client publishes accepted for fanout.",
	})
	Dropped = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "wirefan_messages_dropped_total",
		Help: "Messages not delivered to a subscriber because its send buffer was full, by reason (slow_consumer: the subscriber is disconnected; drop_oldest: the message that waited longest was dropped to make room, or the new one that still did not fit; drop_newest: the new message was dropped).",
	}, []string{"reason"})
	Latency = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "wirefan_broadcast_latency_seconds",
		Help:    "Seconds a publish spends in the fanout's Broadcast call: queueing onto each subscriber's send buffer (per-conn) or handing off to a worker (sharded). Socket writes happen later and are not included.",
		Buckets: prometheus.ExponentialBuckets(0.0001, 2, 16),
	})
	UpgradeRej = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "wirefan_upgrade_rejected_total",
		Help: "WebSocket upgrade requests refused before the handshake, by reason (bad_key, store_error, phantom_cap, draining).",
	}, []string{"reason"})
	AuthFails = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "wirefan_auth_failures_total",
		Help: "Failed subscribe-token checks on private- and presence- channels.",
	})
	RateLimited = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "wirefan_rate_limited_total",
		Help: "Requests refused by a rate limit, by whose limit it was (scope: conn for one connection, key_ip for one client address on one API key, key for a whole API key) and what was refused (op: publish, or control for subscribe and unsubscribe).",
	}, []string{"scope", "op"})
	ConnClosed = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "wirefan_conn_closed_total",
		Help: "WebSocket connections that have ended, by reason (client: the client closed it, its connection broke or it broke the protocol; message_too_big: it sent a message over the size limit; slow_consumer: its send buffer was full; key_revoked: its API key was revoked; shutdown: the server was stopping; liveness: no answer to a ping in time; write_timeout: it stopped taking data).",
	}, []string{"reason"})
)

// readValue extracts the current value from a gauge or counter collector by
// serializing it into the wire DTO. This is the same data /metrics exposes,
// read in-process, so _wirefan-stats snapshots always agree with Prometheus.
func readValue(m prometheus.Metric) float64 {
	var d dto.Metric
	if err := m.Write(&d); err != nil {
		return 0
	}
	if d.Gauge != nil {
		return d.Gauge.GetValue()
	}
	if d.Counter != nil {
		return d.Counter.GetValue()
	}
	return 0
}

// readVecTotal sums every child of a CounterVec (all label combinations).
// Collect is used because a Vec has no single value to Write; each child is
// still read from the same collectors /metrics exposes.
func readVecTotal(vec *prometheus.CounterVec) float64 {
	ch := make(chan prometheus.Metric)
	go func() {
		vec.Collect(ch)
		close(ch)
	}()
	var total float64
	for m := range ch {
		total += readValue(m)
	}
	return total
}

// SnapshotBasic returns the counters the _wirefan-stats system channel
// publishes. The "connections", "channels", "published", and "dropped" keys
// are a contract with the demo client's stat tiles (web/index.html data-stat
// attributes); "messages_published_total" is kept as a Prometheus-shaped
// alias of "published". Every value is read from the same source /metrics
// exposes, including "channels", so the stats channel and the Prometheus
// endpoint cannot disagree.
func SnapshotBasic() map[string]int64 {
	published := int64(readValue(Published))
	return map[string]int64{
		"connections":              int64(readValue(Connections)),
		"channels":                 int64(channelCount()),
		"published":                published,
		"messages_published_total": published,
		"dropped":                  int64(readVecTotal(Dropped)),
	}
}

var registerOnce sync.Once

// Register registers all wirefan metrics with the default Prometheus registry.
// Idempotent: subsequent calls are no-ops thanks to sync.Once.
func Register() {
	registerOnce.Do(realRegister)
}

func realRegister() {
	prometheus.MustRegister(
		prometheus.NewGaugeFunc(
			prometheus.GaugeOpts{
				Name: "wirefan_channels",
				Help: "Channels in the registry, read at scrape time; includes the _wirefan-stats system channel.",
			},
			channelCount,
		),
	)
	prometheus.MustRegister(
		Connections,
		Published,
		Dropped,
		Latency,
		UpgradeRej,
		AuthFails,
		RateLimited,
		ConnClosed,
	)
	// Expose every series at 0 from the start. A series that first shows up
	// with its first event is already at 1 by then, so rate() misses that event.
	for _, scope := range []string{"conn", "key_ip", "key"} {
		for _, op := range []string{"publish", "control"} {
			RateLimited.WithLabelValues(scope, op)
		}
	}
	for _, reason := range []string{"slow_consumer", "drop_oldest", "drop_newest"} {
		Dropped.WithLabelValues(reason)
	}
	for _, reason := range []string{"client", "message_too_big", "slow_consumer", "key_revoked", "shutdown", "liveness", "write_timeout"} {
		ConnClosed.WithLabelValues(reason)
	}
	for _, reason := range []string{"bad_key", "store_error", "phantom_cap", "draining"} {
		UpgradeRej.WithLabelValues(reason)
	}
}
