// Package httpapi translates HTTP requests into calls on the mnemo package.
package httpapi

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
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
	// Logger records the errors that a response hides. Nil discards them.
	Logger *slog.Logger
}

// NewServer returns the handler for every route of the service.
func NewServer(deps Deps) http.Handler {
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.DiscardHandler)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", healthz)
	mux.HandleFunc("GET /readyz", readyz(deps.Ready))
	mux.HandleFunc("POST /v1/episodes", loopbackOnly(deps.Authenticate("write", deps.postEpisodes)))
	mux.HandleFunc("POST /v1/recall", loopbackOnly(deps.Authenticate("read", deps.postRecall)))
	mux.HandleFunc("GET /v1/facts/{id}", loopbackOnly(deps.Authenticate("read", deps.getFact)))
	return mux
}

// loopbackOnly serves only requests whose Host names the loopback interface:
// a web page that rebinds its own DNS name to 127.0.0.1 is same-origin with
// the service but sends its own name as Host (TH-3). The Bearer credential
// also stops such a page, which cannot know the key; whether to keep this
// rule or make the allowed hosts configurable is open (open-questions §3).
func loopbackOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(r.Host) {
			writeError(w, http.StatusMisdirectedRequest, "MISDIRECTED_REQUEST", "Host must name the loopback interface")
			return
		}
		next(w, r)
	}
}

func isLoopbackHost(host string) bool {
	name, _, err := net.SplitHostPort(host)
	if err != nil {
		name = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	}
	if strings.EqualFold(name, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(name)
	return err == nil && ip.IsLoopback()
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
