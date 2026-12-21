// Package httpapi translates HTTP requests into calls on the mnemo package.
package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/DrewGGM/mnemo"
)

// readyTimeout bounds the readiness check so a hung database turns into a
// 503 before the orchestrator's own probe timeout.
const readyTimeout = 2 * time.Second

// Deps holds what the handlers delegate to.
type Deps struct {
	// Ready reports whether the service can take traffic. Its error never
	// reaches the response body.
	Ready func(ctx context.Context) error
	// Memory serves the /v1 routes.
	Memory *mnemo.Memory
	// Logger records the errors that a response hides and the refused
	// credentials. Nil discards them.
	Logger *slog.Logger
	// Metrics counts the requests for GET /metrics; it is also the
	// Observer of Memory. Nil is a Metrics of this server alone.
	Metrics *Metrics

	// keys and failures are the rate limiters that NewServer creates, and
	// now their clock, time.Now unless a test stops it.
	keys, failures *limiter
	now            func() time.Time
	// extractionWait is extractionWait unless a test shortens it.
	extractionWait time.Duration
}

// NewServer returns the handler for every route of the service.
func NewServer(deps Deps) http.Handler {
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.DiscardHandler)
	}
	if deps.now == nil {
		deps.now = time.Now
	}
	if deps.extractionWait == 0 {
		deps.extractionWait = extractionWait
	}
	if deps.Metrics == nil {
		deps.Metrics = NewMetrics()
	}
	deps.keys = newLimiter(keyRate, keyBurst)
	deps.failures = newLimiter(failRate, failBurst)
	mux := http.NewServeMux()
	for _, rt := range deps.routes() {
		name := rt.method + " " + rt.pattern
		h := rt.handler
		if rt.scope != "" {
			h = deps.authenticate(rt.scope, h)
		}
		mux.HandleFunc(name, deps.Metrics.instrument(name, h))
	}
	return mux
}

// route is one row of the route table, which api/openapi.yaml mirrors
// (TestContract_RoutesMatchOpenAPI). scope is the one a key needs; routes
// without a scope take no credential.
type route struct {
	method, pattern, scope string
	handler                http.HandlerFunc
}

func (d Deps) routes() []route {
	return []route{
		{http.MethodGet, "/healthz", "", healthz},
		{http.MethodGet, "/readyz", "", readyz(d.Ready)},
		{http.MethodGet, "/metrics", "", d.serveMetrics},
		{http.MethodPost, "/v1/episodes", "write", d.postEpisodes},
		{http.MethodPost, "/v1/recall", "read", d.postRecall},
		{http.MethodGet, "/v1/subjects/{subject}/facts", "read", d.listFacts},
		{http.MethodGet, "/v1/subjects/{subject}/timeline", "read", d.getTimeline},
		{http.MethodPost, "/v1/subjects/{subject}/consolidate", "write", d.postConsolidate},
		{http.MethodPost, "/v1/subjects/{subject}/forget", "write", d.postForget},
		{http.MethodGet, "/v1/facts/{id}", "read", d.getFact},
		{http.MethodGet, "/v1/jobs/{id}", "read", d.getJob},
		{http.MethodGet, "/v1/usage", "read", d.getUsage},
	}
}

// healthz reports liveness only: it never touches the database, so an
// orchestrator does not restart the process when PostgreSQL is down.
func healthz(w http.ResponseWriter, _ *http.Request) {
	writeText(w, http.StatusOK, "ok\n")
}

func readyz(ready func(context.Context) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
		defer cancel()
		if err := ready(ctx); err != nil {
			writeText(w, http.StatusServiceUnavailable, "not ready\n")
			return
		}
		writeText(w, http.StatusOK, "ok\n")
	}
}

func writeText(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}
