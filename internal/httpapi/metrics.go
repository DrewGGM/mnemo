package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DrewGGM/mnemo"
)

// statsMaxAge is how long /metrics reuses the saturation it read from the
// database: the route takes no credential, so a client that scrapes it in a
// loop costs one query every few seconds, not one per request.
const statsMaxAge = 5 * time.Second

// buckets bound the duration histograms, in seconds, from a fast recall to
// the 4-minute deadline of a job.
var buckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300}

// Metrics counts what the service does, for GET /metrics in the text format
// of Prometheus, with counters and histograms of fixed buckets and no
// metrics library (AD-3). It is the mnemo.Observer of the service. Its
// labels hold routes, codes, stages, models and reasons, never content.
type Metrics struct {
	requests, requestSeconds *family
	stageSeconds, jobSeconds *family
	providerErrors, tokens   *family
	authFailures, degraded   *family
	statsMu                  sync.Mutex
	stats                    mnemo.Stats
	statsAt                  time.Time
	statsOK                  bool
}

// NewMetrics returns Metrics with every series at zero.
func NewMetrics() *Metrics {
	return &Metrics{
		requests:       newFamily("mnemo_http_requests_total", "HTTP requests served, by route and status code.", "counter", nil, "route", "code"),
		requestSeconds: newFamily("mnemo_http_request_duration_seconds", "Time to serve an HTTP request.", "histogram", buckets, "route", "code"),
		stageSeconds:   newFamily("mnemo_recall_stage_duration_seconds", "Time of each stage of recall.", "histogram", buckets, "stage"),
		jobSeconds:     newFamily("mnemo_job_duration_seconds", "Time of a job's attempt, from its claim, by how it ended.", "histogram", buckets, "kind", "status"),
		providerErrors: newFamily("mnemo_provider_errors_total", "Failed model calls; provider is unknown when the call reported none.", "counter", nil, "provider", "op", "kind"),
		tokens:         newFamily("mnemo_provider_tokens_total", "Tokens that model calls consumed.", "counter", nil, "provider", "model", "direction"),
		authFailures:   newFamily("mnemo_auth_failures_total", "Requests refused for their credential, by reason.", "counter", nil, "reason"),
		degraded:       newFamily("mnemo_recall_degraded_total", "Recalls that skipped a part that failed: vector or rerank.", "counter", nil, "source"),
	}
}

// ProviderCall counts the tokens of a model call, or the failure.
func (m *Metrics) ProviderCall(op string, u mnemo.Usage, _ time.Duration, err error) {
	if err != nil {
		provider := u.Provider
		if provider == "" {
			provider = "unknown"
		}
		kind := "error"
		if errors.Is(err, context.DeadlineExceeded) {
			kind = "timeout"
		}
		m.providerErrors.add(1, provider, op, kind)
	}
	if u.InputTokens > 0 {
		m.tokens.add(float64(u.InputTokens), u.Provider, u.Model, "input")
	}
	if u.OutputTokens > 0 {
		m.tokens.add(float64(u.OutputTokens), u.Provider, u.Model, "output")
	}
}

// Stage records the duration of a stage of recall; other operations have
// no series.
func (m *Metrics) Stage(op, stage string, d time.Duration) {
	if op == "recall" {
		m.stageSeconds.observe(d.Seconds(), stage)
	}
}

// Degraded counts a recall that skipped a part; other operations have no
// series.
func (m *Metrics) Degraded(op, part string) {
	if op == "recall" {
		m.degraded.add(1, part)
	}
}

// Job records the duration of a job's attempt.
func (m *Metrics) Job(kind, outcome string, d time.Duration) {
	m.jobSeconds.observe(d.Seconds(), kind, outcome)
}

func (m *Metrics) authFailure(reason string) {
	m.authFailures.add(1, reason)
}

// instrument counts the requests of route and their duration.
func (m *Metrics) instrument(route string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, code: http.StatusOK}
		next(sw, r)
		code := strconv.Itoa(sw.code)
		m.requests.add(1, route, code)
		m.requestSeconds.observe(time.Since(start).Seconds(), route, code)
	}
}

// statusWriter keeps the status code a handler sent.
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) {
	w.code = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// serveMetrics writes every series and, if the database answers, the
// saturation of the queue and of the pool.
func (d Deps) serveMetrics(w http.ResponseWriter, r *http.Request) {
	var b strings.Builder
	for _, f := range []*family{
		d.Metrics.requests, d.Metrics.requestSeconds, d.Metrics.stageSeconds, d.Metrics.jobSeconds,
		d.Metrics.providerErrors, d.Metrics.tokens, d.Metrics.authFailures, d.Metrics.degraded,
	} {
		f.write(&b)
	}
	if s, ok := d.Metrics.saturation(r.Context(), d.Memory, d.now()); ok {
		writeGauge(&b, "mnemo_jobs_queued", "Jobs waiting to run, ready or not, over every tenant.", float64(s.QueuedJobs))
		writeGauge(&b, "mnemo_jobs_oldest_age_seconds", "How long the ready job that has waited longest has waited.", s.OldestJobWait.Seconds())
		writeGauge(&b, "mnemo_db_pool_connections_in_use", "Connections of the pool taken.", float64(s.ConnsInUse))
	} else {
		d.Logger.Warn("metrics without the saturation of the queue: the database did not answer")
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(b.String()))
}

// saturation returns the stats read at most statsMaxAge before now, or
// reads them again.
func (m *Metrics) saturation(ctx context.Context, mem *mnemo.Memory, now time.Time) (mnemo.Stats, bool) {
	m.statsMu.Lock()
	defer m.statsMu.Unlock()
	if now.Sub(m.statsAt) < statsMaxAge {
		return m.stats, m.statsOK
	}
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	s, err := mem.Stats(ctx)
	m.stats, m.statsOK, m.statsAt = s, err == nil, now
	return s, err == nil
}

func writeGauge(b *strings.Builder, name, help string, v float64) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s gauge\n%s %s\n", name, help, name, name, formatFloat(v))
}

// family is a metric with labels: a counter, whose series hold a sum, or a
// histogram, whose series count observations per bucket.
type family struct {
	name, help, kind string
	labels           []string
	bounds           []float64
	mu               sync.Mutex
	series           map[string]*series
}

type series struct {
	values []string
	// sum is the counter's value, or the sum of the histogram's
	// observations.
	sum float64
	// counts[i] counts the observations of at most bounds[i]; count, all.
	counts []uint64
	count  uint64
}

func newFamily(name, help, kind string, bounds []float64, labels ...string) *family {
	return &family{name: name, help: help, kind: kind, labels: labels, bounds: bounds, series: map[string]*series{}}
}

// at returns the series of values, created at zero if new; f.mu is held.
func (f *family) at(values []string) *series {
	key := strings.Join(values, "\x00")
	s, ok := f.series[key]
	if !ok {
		s = &series{values: values, counts: make([]uint64, len(f.bounds))}
		f.series[key] = s
	}
	return s
}

func (f *family) add(v float64, values ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.at(values).sum += v
}

func (f *family) observe(v float64, values ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.at(values)
	s.sum += v
	s.count++
	for i, bound := range f.bounds {
		if v <= bound {
			s.counts[i]++
		}
	}
}

// write renders the family in the text format, its series in the order of
// their labels so that two scrapes compare line by line.
func (f *family) write(b *strings.Builder) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s %s\n", f.name, f.help, f.name, f.kind)
	keys := make([]string, 0, len(f.series))
	for k := range f.series {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		s := f.series[k]
		labels := f.labelText(s.values)
		if f.kind == "counter" {
			fmt.Fprintf(b, "%s{%s} %s\n", f.name, labels, formatFloat(s.sum))
			continue
		}
		for i, bound := range f.bounds {
			fmt.Fprintf(b, "%s_bucket{%s,le=\"%s\"} %d\n", f.name, labels, formatFloat(bound), s.counts[i])
		}
		fmt.Fprintf(b, "%s_bucket{%s,le=\"+Inf\"} %d\n", f.name, labels, s.count)
		fmt.Fprintf(b, "%s_sum{%s} %s\n%s_count{%s} %d\n", f.name, labels, formatFloat(s.sum), f.name, labels, s.count)
	}
}

func (f *family) labelText(values []string) string {
	pairs := make([]string, len(values))
	for i, v := range values {
		pairs[i] = f.labels[i] + `="` + escapeLabel(v) + `"`
	}
	return strings.Join(pairs, ",")
}

// escapeLabel escapes a label value as the text format requires.
func escapeLabel(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}
