package collector

import (
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// APIQuota tracks a project's Hyperping REST quota as the server reports it
// in the `ratelimit` response header (`"800-in-1hr"; r=640; t=2293`: limit,
// remaining, seconds to reset). MCP calls count toward the same quota, and
// the server's count includes every pod and every earlier process, so this
// is the one number that survives restarts and replicas.
//
// The MCP budget consults it before each call: MCP only spends quota that
// the exporter's own REST calls (the up/down data) will not need before the
// window resets.
type APIQuota struct {
	mu        sync.Mutex
	now       func() time.Time
	logger    *slog.Logger
	seen      bool
	limit     int
	remaining int
	resetAt   time.Time
	rest      []time.Time // own REST requests, last restRateWindow
	holding   bool
	onFirst   func(limit int)
	firstDone bool

	limitG, remainingG, resetG prometheus.Gauge
}

// restRateWindow is how far back the exporter's own REST call rate is
// measured to project what REST still needs before the quota resets.
const restRateWindow = 10 * time.Minute

// NewAPIQuota registers the per-project quota gauges and returns a tracker.
func NewAPIQuota(registry *prometheus.Registry, namespace, project string) *APIQuota {
	cl := prometheus.Labels{"project": resolveProjectID(project)}
	g := func(name, help string) prometheus.Gauge {
		return prometheus.NewGauge(prometheus.GaugeOpts{Namespace: namespace, Subsystem: "api_rate_limit", Name: name, Help: help, ConstLabels: cl})
	}
	q := &APIQuota{
		now:        time.Now,
		limitG:     g("limit", "Hyperping REST quota of the project per window, from the `ratelimit` response header (800 an hour by default). MCP calls count toward it."),
		remainingG: g("remaining", "Requests left in the project's current Hyperping REST quota window, from the `ratelimit` response header. Counts every client of the project, not only this exporter."),
		resetG:     g("reset_seconds", "Seconds until the project's Hyperping REST quota window resets, from the `ratelimit` response header."),
	}
	if registry != nil {
		registry.MustRegister(q.limitG, q.remainingG, q.resetG)
	}
	return q
}

// WithLogger sets where hold/resume transitions are logged.
func (q *APIQuota) WithLogger(l *slog.Logger) *APIQuota {
	if q != nil {
		q.logger = l
	}
	return q
}

// OnFirstObservation registers f to run once, with the quota limit, when
// the first `ratelimit` header arrives.
func (q *APIQuota) OnFirstObservation(f func(limit int)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.onFirst = f
}

// Transport wraps base so every response's `ratelimit` header updates q.
// rest marks the project's REST client: its requests feed the REST rate
// that MCP leaves room for.
func (q *APIQuota) Transport(base http.RoundTripper, rest bool) http.RoundTripper {
	return &quotaTransport{base: base, q: q, rest: rest}
}

type quotaTransport struct {
	base http.RoundTripper
	q    *APIQuota
	rest bool
}

func (t *quotaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.rest {
		t.q.recordREST()
	}
	resp, err := t.base.RoundTrip(req)
	if resp != nil {
		if limit, rem, reset, ok := parseRateLimitHeader(resp.Header.Get("ratelimit")); ok {
			t.q.observe(limit, rem, reset)
		}
	}
	return resp, err
}

var reRateLimitPolicy = regexp.MustCompile(`^"(\d+)-in-[^"]*"$`)

// parseRateLimitHeader parses Hyperping's `ratelimit` header value, e.g.
// `"2000-in-1hr"; r=1992; t=3481`. Anything else returns ok=false.
func parseRateLimitHeader(v string) (limit, remaining int, reset time.Duration, ok bool) {
	parts := strings.Split(v, ";")
	m := reRateLimitPolicy.FindStringSubmatch(strings.TrimSpace(parts[0]))
	if m == nil {
		return 0, 0, 0, false
	}
	limit, _ = strconv.Atoi(m[1])
	haveR, haveT := false, false
	for _, p := range parts[1:] {
		k, val, found := strings.Cut(strings.TrimSpace(p), "=")
		if !found {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(val))
		if err != nil || n < 0 {
			return 0, 0, 0, false
		}
		switch strings.TrimSpace(k) {
		case "r":
			remaining, haveR = n, true
		case "t":
			reset, haveT = time.Duration(n)*time.Second, true
		}
	}
	if !haveR || !haveT || limit <= 0 {
		return 0, 0, 0, false
	}
	return limit, remaining, reset, true
}

func (q *APIQuota) recordREST() {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now()
	q.rest = append(q.rest, now)
	cut := 0
	for cut < len(q.rest) && now.Sub(q.rest[cut]) > restRateWindow {
		cut++
	}
	q.rest = q.rest[cut:]
}

func (q *APIQuota) observe(limit, remaining int, reset time.Duration) {
	q.mu.Lock()
	q.seen, q.limit, q.remaining, q.resetAt = true, limit, remaining, q.now().Add(reset)
	var first func(int)
	if !q.firstDone && q.onFirst != nil {
		first, q.firstDone = q.onFirst, true
	}
	q.mu.Unlock()
	q.limitG.Set(float64(limit))
	q.remainingG.Set(float64(remaining))
	q.resetG.Set(reset.Seconds())
	if first != nil {
		first(limit)
	}
}

// restReserveLocked is what the exporter's own REST calls are projected to
// need before the window resets, plus a margin (2% of the limit, at least 5)
// for other clients and rounding.
func (q *APIQuota) restReserveLocked(now time.Time) int {
	span := restRateWindow
	if len(q.rest) > 0 {
		span = min(span, max(now.Sub(q.rest[0]), time.Minute))
	}
	n := 0
	for _, s := range q.rest {
		if now.Sub(s) <= restRateWindow {
			n++
		}
	}
	untilReset := q.resetAt.Sub(now)
	projected := int(float64(n) * untilReset.Seconds() / span.Seconds())
	return projected + max(5, q.limit/50)
}

// takeMCP reports whether one MCP call may spend quota now and, if so,
// counts it against the remaining quota until the next header corrects
// it. When it may not, wait is the time to the window reset.
func (q *APIQuota) takeMCP() (ok bool, wait time.Duration) {
	if q == nil {
		return true, 0
	}
	q.mu.Lock()
	now := q.now()
	if !q.seen || !now.Before(q.resetAt) {
		// No header yet, or its window is over: nothing to go by.
		ok = true
	} else {
		reserve := q.restReserveLocked(now)
		ok = q.remaining > reserve
		if ok {
			q.remaining--
		} else {
			wait = q.resetAt.Sub(now)
		}
	}
	changed := ok == q.holding
	q.holding = !ok
	remaining, limit, logger := q.remaining, q.limit, q.logger
	q.mu.Unlock()

	if changed && logger != nil {
		if ok {
			logger.Info("MCP calls resumed: the REST quota has room again", "remaining", remaining, "limit", limit)
		} else {
			logger.Warn("MCP calls held back to keep the REST quota for monitoring data; per-monitor MCP values stay stale until the quota window resets",
				"remaining", remaining, "limit", limit, "resets_in", wait.Round(time.Second).String())
		}
	}
	return ok, wait
}
