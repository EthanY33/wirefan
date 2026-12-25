package metrics

import (
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// TestSnapshotBasicTracksCollectors mutates the live collectors and checks
// the snapshot reflects them. Deltas (not absolutes) are asserted because
// the collectors are package-level singletons shared with other tests.
func TestSnapshotBasicTracksCollectors(t *testing.T) {
	before := SnapshotBasic()

	Connections.Inc()
	Connections.Inc()
	Published.Inc()
	Dropped.WithLabelValues("slow_consumer").Inc()
	Dropped.WithLabelValues("drop_oldest").Inc()

	after := SnapshotBasic()
	if got := after["connections"] - before["connections"]; got != 2 {
		t.Errorf("connections delta = %d, want 2", got)
	}
	if got := after["messages_published_total"] - before["messages_published_total"]; got != 1 {
		t.Errorf("published delta = %d, want 1", got)
	}
	// "published" is the demo-tile key; it must always mirror the
	// Prometheus-shaped alias.
	if after["published"] != after["messages_published_total"] {
		t.Errorf("published = %d, want alias of messages_published_total = %d",
			after["published"], after["messages_published_total"])
	}
	// "dropped" sums every reason label of the CounterVec.
	if got := after["dropped"] - before["dropped"]; got != 2 {
		t.Errorf("dropped delta = %d, want 2", got)
	}

	Connections.Dec()
	Connections.Dec()

	final := SnapshotBasic()
	if got := final["connections"]; got != before["connections"] {
		t.Errorf("connections = %d after restore, want %d", got, before["connections"])
	}
}

// TestChannelSourceBacksGaugeAndSnapshot proves wirefan_channels is
// wired to a live source rather than reporting a constant 0, which is what
// it did before the source callback existed.
func TestChannelSourceBacksGaugeAndSnapshot(t *testing.T) {
	t.Cleanup(func() { SetChannelSource(nil) })

	SetChannelSource(nil)
	if got := channelCount(); got != 0 {
		t.Errorf("channelCount with no source = %v, want 0", got)
	}
	if got := SnapshotBasic()["channels"]; got != 0 {
		t.Errorf("snapshot channels with no source = %d, want 0", got)
	}

	n := 3
	SetChannelSource(func() int { return n })
	if got := channelCount(); got != 3 {
		t.Errorf("channelCount = %v, want 3", got)
	}
	if got := SnapshotBasic()["channels"]; got != 3 {
		t.Errorf("snapshot channels = %d, want 3", got)
	}

	// Read at call time, not captured at install time: the whole point of a
	// callback is that channel churn is reflected without re-registration.
	n = 7
	if got := channelCount(); got != 7 {
		t.Errorf("channelCount after change = %v, want 7", got)
	}
	if got := SnapshotBasic()["channels"]; got != 7 {
		t.Errorf("snapshot channels after change = %d, want 7", got)
	}
}

// TestExpositionNamesAndHelp pins the /metrics surface that 1.0 freezes:
// the exact family names and types, a non-empty Help on every family, and
// the Prometheus naming rule that only counters carry the _total suffix. A
// gauge named *_total reads as a counter to PromQL users and tooling (rate()
// over it is meaningless), which is what wirefan_connections_total and
// wirefan_channels_total did before the rename.
func TestExpositionNamesAndHelp(t *testing.T) {
	Register()
	fams, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	got := map[string]*dto.MetricFamily{}
	for _, f := range fams {
		if strings.HasPrefix(f.GetName(), "wirefan_") {
			got[f.GetName()] = f
		}
	}

	want := map[string]dto.MetricType{
		"wirefan_connections":               dto.MetricType_GAUGE,
		"wirefan_channels":                  dto.MetricType_GAUGE,
		"wirefan_messages_published_total":  dto.MetricType_COUNTER,
		"wirefan_messages_dropped_total":    dto.MetricType_COUNTER,
		"wirefan_broadcast_latency_seconds": dto.MetricType_HISTOGRAM,
		"wirefan_upgrade_rejected_total":    dto.MetricType_COUNTER,
		"wirefan_auth_failures_total":       dto.MetricType_COUNTER,
		"wirefan_rate_limited_total":        dto.MetricType_COUNTER,
		"wirefan_conn_closed_total":         dto.MetricType_COUNTER,
	}
	for name, typ := range want {
		f, ok := got[name]
		if !ok {
			t.Errorf("family %s not exposed", name)
			continue
		}
		if f.GetType() != typ {
			t.Errorf("family %s type = %v, want %v", name, f.GetType(), typ)
		}
		if strings.TrimSpace(f.GetHelp()) == "" {
			t.Errorf("family %s has no Help text", name)
		}
	}
	for name, f := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("unexpected family %s exposed", name)
		}
		if strings.HasSuffix(name, "_total") && f.GetType() != dto.MetricType_COUNTER {
			t.Errorf("family %s is a %v but carries the counter-only _total suffix", name, f.GetType())
		}
	}
}

// TestSeriesExposedBeforeFirstEvent pins the label values of the counters that
// expose every series from the start. A series that first shows up with its
// first event is already at 1 by then, so rate() over it misses that event.
func TestSeriesExposedBeforeFirstEvent(t *testing.T) {
	// The collectors are shared with the other tests, which create series of their
	// own. Without those, and in an empty registry, this is what startup exposes.
	for _, vec := range []*prometheus.CounterVec{RateLimited, ConnClosed, UpgradeRej, Dropped} {
		vec.Reset()
	}
	reg, old := prometheus.NewRegistry(), prometheus.DefaultRegisterer
	prometheus.DefaultRegisterer = reg
	defer func() { prometheus.DefaultRegisterer = old }()
	realRegister()
	fams, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	got := map[string][]string{}
	for _, f := range fams {
		for _, m := range f.GetMetric() {
			var labels []string
			for _, l := range m.GetLabel() {
				labels = append(labels, l.GetName()+"="+l.GetValue())
			}
			got[f.GetName()] = append(got[f.GetName()], strings.Join(labels, ","))
		}
	}

	for name, want := range map[string][]string{
		"wirefan_rate_limited_total": {
			"op=control,scope=conn", "op=control,scope=key", "op=control,scope=key_ip",
			"op=publish,scope=conn", "op=publish,scope=key", "op=publish,scope=key_ip",
		},
		"wirefan_conn_closed_total": {
			"reason=client", "reason=key_revoked", "reason=liveness", "reason=message_too_big",
			"reason=shutdown", "reason=slow_consumer", "reason=write_timeout",
		},
		"wirefan_upgrade_rejected_total": {
			"reason=bad_key", "reason=draining", "reason=phantom_cap", "reason=store_error",
		},
		"wirefan_messages_dropped_total": {
			"reason=drop_newest", "reason=drop_oldest", "reason=slow_consumer",
		},
	} {
		slices.Sort(got[name])
		if !slices.Equal(got[name], want) {
			t.Errorf("%s has series %q, want %q", name, got[name], want)
		}
	}
}
