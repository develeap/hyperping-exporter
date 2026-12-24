package collector

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// MCPFreshness tracks when each monitor's per-monitor MCP values (response
// time, MTTA, anomalies) were last refreshed, per tier, and exports the age
// of the oldest one as hyperping_mcp_oldest_value_age_seconds{tier,metric}.
// With a call budget monitors are refreshed in turn, so some values are
// always older than the last refresh; this age stays bounded when that
// works and grows when MCP is starved (quota held, rate limited, failing).
type MCPFreshness struct {
	mu   sync.Mutex
	now  func() time.Time
	last map[[2]string]map[string]time.Time // (tier, metric) -> uuid -> refreshed at
	desc *prometheus.Desc
}

func newMCPFreshness(namespace string, constLabels prometheus.Labels) *MCPFreshness {
	return &MCPFreshness{
		now:  time.Now,
		last: map[[2]string]map[string]time.Time{},
		desc: prometheus.NewDesc(prometheus.BuildFQName(namespace, "mcp", "oldest_value_age_seconds"),
			"Age of the oldest per-monitor MCP value (metric: response_time, mtta, anomalies) of the tier: time since that monitor's value was last refreshed, or since the exporter started tracking it. Bounded in steady state, even when monitors are refreshed in turn; growing means MCP data is starved (quota held, rate limited or failing). Absent until the tier's first MCP refresh.",
			[]string{"tier", "metric"}, constLabels),
	}
}

// track sets the monitors a (tier, metric) covers: monitors no longer listed
// are dropped, new ones start counting from now.
func (f *MCPFreshness) track(tier, metric string, uuids []string) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key := [2]string{tier, metric}
	old := f.last[key]
	next := make(map[string]time.Time, len(uuids))
	now := f.now()
	for _, u := range uuids {
		if t, ok := old[u]; ok {
			next[u] = t
		} else {
			next[u] = now
		}
	}
	f.last[key] = next
}

// mark records that the given monitors' values were refreshed now.
func (f *MCPFreshness) mark(tier, metric string, uuids ...string) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.last[[2]string{tier, metric}]
	if m == nil {
		return
	}
	now := f.now()
	for _, u := range uuids {
		if _, ok := m[u]; ok {
			m[u] = now
		}
	}
}

func (f *MCPFreshness) oldestAge(tier, metric string) (time.Duration, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.last[[2]string{tier, metric}]
	if len(m) == 0 {
		return 0, false
	}
	var oldest time.Time
	for _, t := range m {
		if oldest.IsZero() || t.Before(oldest) {
			oldest = t
		}
	}
	return f.now().Sub(oldest), true
}

// Describe implements prometheus.Collector.
func (f *MCPFreshness) Describe(ch chan<- *prometheus.Desc) { ch <- f.desc }

// Collect implements prometheus.Collector.
func (f *MCPFreshness) Collect(ch chan<- prometheus.Metric) {
	f.mu.Lock()
	keys := make([][2]string, 0, len(f.last))
	for k := range f.last {
		keys = append(keys, k)
	}
	f.mu.Unlock()
	for _, k := range keys {
		if age, ok := f.oldestAge(k[0], k[1]); ok {
			ch <- prometheus.MustNewConstMetric(f.desc, prometheus.GaugeValue, age.Seconds(), k[0], k[1])
		}
	}
}
