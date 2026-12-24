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
	firstREST time.Time // first own REST request: how much rate history exists

	parsedAny, unparsedWarned bool
	unparsed                  int
	lastUnparsed              string

	// Project-wide usage, from successive headers in one window: what the
	// server counted beyond this process's own MCP calls (its REST calls,
	// other pods, other clients of the key).
	lastHdrRemaining int
	lastHdrResetAt   time.Time
	mcpSinceHdr      int
	used             []usedSample

	registry                   *prometheus.Registry // tests only
	limitD, remainingD, resetD *prometheus.Desc
}

type usedSample struct {
	at time.Time
	n  int
}

// minRESTPerMinute is the REST rate the reserve assumes until restRateWindow
// of history exists, so a restart late in a quota window cannot let MCP take
// what REST will need (the hot tier alone makes about 5 calls a minute).
const minRESTPerMinute = 6

// restRateWindow is how far back the exporter's own REST call rate is
// measured to project what REST still needs before the quota resets.
const restRateWindow = 10 * time.Minute

// NewAPIQuota registers the per-project quota series and returns a tracker.
// The series are exported only once a `ratelimit` header has been parsed,
// so they are absent (not 0) until the quota is actually known.
func NewAPIQuota(registry *prometheus.Registry, namespace, project string) *APIQuota {
	cl := prometheus.Labels{"project": resolveProjectID(project)}
	d := func(name, help string) *prometheus.Desc {
		return prometheus.NewDesc(prometheus.BuildFQName(namespace, "api_rate_limit", name), help, nil, cl)
	}
	q := &APIQuota{
		now:        time.Now,
		limitD:     d("limit", "Hyperping REST quota of the project per window, from the `ratelimit` response header (800 an hour by default). MCP calls count toward it. Absent until a header has been read."),
		remainingD: d("remaining", "Requests left in the project's Hyperping REST quota window as of the last response, from the `ratelimit` header. Counts every client of the project. Absent until a header has been read."),
		resetD:     d("reset_timestamp_seconds", "Unix time at which the project's Hyperping REST quota window resets, from the last response's `ratelimit` header. Absent until a header has been read."),
	}
	if registry != nil {
		registry.MustRegister(q)
	}
	return q
}

// Describe implements prometheus.Collector.
func (q *APIQuota) Describe(ch chan<- *prometheus.Desc) {
	ch <- q.limitD
	ch <- q.remainingD
	ch <- q.resetD
}

// Collect implements prometheus.Collector: nothing until the first header.
func (q *APIQuota) Collect(ch chan<- prometheus.Metric) {
	q.mu.Lock()
	seen, limit, remaining, resetAt := q.parsedAny, q.limit, q.lastHdrRemaining, q.resetAt
	q.mu.Unlock()
	if !seen {
		return
	}
	ch <- prometheus.MustNewConstMetric(q.limitD, prometheus.GaugeValue, float64(limit))
	ch <- prometheus.MustNewConstMetric(q.remainingD, prometheus.GaugeValue, float64(remaining))
	ch <- prometheus.MustNewConstMetric(q.resetD, prometheus.GaugeValue, float64(resetAt.Unix()))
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
		t.q.noteHeader(resp.Header.Get("ratelimit"))
	}
	return resp, err
}

var reRateLimitPolicy = regexp.MustCompile(`^"(\d+)-in-[^"]*"$`)

// parseRateLimitHeader parses Hyperping's `ratelimit` header value. Two
// forms are accepted:
//
//   - `limit=800, remaining=537, reset=790`: what the production API sends
//     (observed on /v1/*, /v2/outages and the MCP endpoint).
//   - `"800-in-1hr"; r=640; t=2293`: the form in Hyperping's docs.
//
// Anything else returns ok=false.
func parseRateLimitHeader(v string) (limit, remaining int, reset time.Duration, ok bool) {
	haveL, haveR, haveT := false, false, false
	for _, part := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ';' }) {
		part = strings.TrimSpace(part)
		if m := reRateLimitPolicy.FindStringSubmatch(part); m != nil {
			limit, _ = strconv.Atoi(m[1])
			haveL = true
			continue
		}
		k, val, found := strings.Cut(part, "=")
		if !found {
			return 0, 0, 0, false
		}
		n, err := strconv.Atoi(strings.TrimSpace(val))
		if err != nil || n < 0 {
			return 0, 0, 0, false
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "limit", "l":
			limit, haveL = n, true
		case "remaining", "r":
			remaining, haveR = n, true
		case "reset", "t":
			reset, haveT = time.Duration(n)*time.Second, true
		}
	}
	if !haveL || !haveR || !haveT || limit <= 0 {
		return 0, 0, 0, false
	}
	return limit, remaining, reset, true
}

// unparsedHeaderLimit is how many responses without a parsable `ratelimit`
// header (and none with one) are seen before saying so, once.
const unparsedHeaderLimit = 10

// noteHeader records one response's `ratelimit` header value ("" when
// absent).
func (q *APIQuota) noteHeader(v string) {
	if limit, rem, reset, ok := parseRateLimitHeader(v); ok {
		q.mu.Lock()
		q.parsedAny = true
		q.mu.Unlock()
		q.observe(limit, rem, reset)
		return
	}
	q.mu.Lock()
	if q.parsedAny || q.unparsedWarned {
		q.mu.Unlock()
		return
	}
	q.unparsed++
	if v != "" {
		q.lastUnparsed = v
	}
	warn := q.unparsed >= unparsedHeaderLimit
	if warn {
		q.unparsedWarned = true
	}
	last, logger := q.lastUnparsed, q.logger
	q.mu.Unlock()
	if warn && logger != nil {
		if last == "" {
			last = "(absent)"
		}
		logger.Warn("Hyperping ratelimit header not understood: the REST quota metrics stay empty and MCP calls do not yield to REST; please report the header value",
			"responses", unparsedHeaderLimit, "ratelimit", last)
	}
}

func (q *APIQuota) recordREST() {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now()
	if q.firstREST.IsZero() {
		q.firstREST = now
	}
	q.rest = append(q.rest, now)
	cut := 0
	for cut < len(q.rest) && now.Sub(q.rest[cut]) > restRateWindow {
		cut++
	}
	q.rest = q.rest[cut:]
}

func (q *APIQuota) observe(limit, remaining int, reset time.Duration) {
	q.mu.Lock()
	now := q.now()
	resetAt := now.Add(reset)
	// Same window as the previous header (reset time unchanged within a
	// minute, count not refilled): what the server counted in between,
	// minus this process's own MCP calls, is the project's other traffic.
	if q.parsedAny && remaining <= q.lastHdrRemaining && absDuration(resetAt.Sub(q.lastHdrResetAt)) < time.Minute {
		if other := q.lastHdrRemaining - remaining - q.mcpSinceHdr; other > 0 {
			q.used = append(q.used, usedSample{at: now, n: other})
		}
	}
	cut := 0
	for cut < len(q.used) && now.Sub(q.used[cut].at) > restRateWindow {
		cut++
	}
	q.used = q.used[cut:]
	q.seen, q.parsedAny, q.limit, q.remaining, q.resetAt = true, true, limit, remaining, resetAt
	q.lastHdrRemaining, q.lastHdrResetAt, q.mcpSinceHdr = remaining, resetAt, 0
	var first func(int)
	if !q.firstDone && q.onFirst != nil {
		first, q.firstDone = q.onFirst, true
	}
	q.mu.Unlock()
	if first != nil {
		first(limit)
	}
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// restReserveLocked is what REST is projected to need before the window
// resets, plus a margin (2% of the limit, at least 5) for rounding. The rate
// is the larger of this process's own REST calls and the project-wide
// non-MCP usage seen in the headers (other pods and clients of the key),
// and at least minRESTPerMinute until restRateWindow of history exists.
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
	perSecond := float64(n) / span.Seconds()
	if len(q.used) > 0 {
		total := 0
		for _, u := range q.used {
			total += u.n
		}
		usedSpan := min(restRateWindow, max(now.Sub(q.used[0].at), time.Minute))
		perSecond = max(perSecond, float64(total)/usedSpan.Seconds())
	}
	if q.firstREST.IsZero() || now.Sub(q.firstREST) < restRateWindow {
		perSecond = max(perSecond, minRESTPerMinute/60.0)
	}
	projected := int(perSecond * untilReset.Seconds())
	return projected + max(5, q.limit/50)
}

// refundMCP gives back a takeMCP decrement for a call that was then not
// sent (skipped by the budget).
func (q *APIQuota) refundMCP() {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.mcpSinceHdr > 0 {
		q.mcpSinceHdr--
		q.remaining++
	}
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
			q.mcpSinceHdr++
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
