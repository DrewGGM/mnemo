// Command mnemo runs the memory service.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/DrewGGM/mnemo"
	"github.com/DrewGGM/mnemo/internal/config"
	"github.com/DrewGGM/mnemo/internal/httpapi"
	"github.com/DrewGGM/mnemo/internal/mcpserver"
	"github.com/DrewGGM/mnemo/internal/provider"
	"github.com/DrewGGM/mnemo/internal/store"
)

const (
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 30 * time.Second
	// writeTimeout counts from the end of the headers, so it covers reading
	// the body (readTimeout), embedding and storing, and the 60 s that
	// POST /v1/episodes?wait=true waits for the extraction.
	writeTimeout    = 120 * time.Second
	idleTimeout     = 120 * time.Second
	shutdownTimeout = 15 * time.Second
	migrateTimeout  = 5 * time.Minute
	adminTimeout    = 30 * time.Second
)

// adminURLVar is read here and never by config.Load, so serve and mcp cannot
// see the credential of the role that bypasses row level security (ADR-0007).
// migrate, tenant create and key create read it.
const adminURLVar = "MNEMO_ADMIN_DATABASE_URL"

// mcpSubjectVar names the subject whose memory `mnemo mcp` serves until a
// credential binds it (T-029).
const mcpSubjectVar = "MNEMO_MCP_SUBJECT"

// devTenant is the development tenant inserted by 0001_init.sql, the only
// one `mnemo mcp` serves until a credential names the tenant (T-029).
var devTenant = [16]byte{15: 1}

var errUsage = errors.New("usage: mnemo serve | mnemo migrate | mnemo mcp | mnemo tenant create <name> | " +
	"mnemo key create --tenant <id> --scopes <read,write,admin> [--subject <id>]")

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

// run writes logs to logOut and the result of an admin subcommand, the
// tenant identifier or the key, alone on stdout.
func run(args []string, getenv func(string) string, stdout, logOut io.Writer) int {
	logger := slog.New(slog.NewJSONHandler(logOut, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	err := dispatch(ctx, args, getenv, stdout, logger)
	switch {
	case errors.Is(err, errUsage):
		logger.Error(err.Error())
		return 2
	case err != nil:
		logger.Error("mnemo failed", "error", err)
		return 1
	}
	return 0
}

func dispatch(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer, logger *slog.Logger) error {
	switch {
	case slices.Equal(args, []string{"serve"}):
		return runServe(ctx, getenv, logger)
	case slices.Equal(args, []string{"migrate"}):
		return runMigrate(ctx, getenv, logger)
	case slices.Equal(args, []string{"mcp"}):
		return runMCP(ctx, getenv, logger)
	case len(args) == 3 && args[0] == "tenant" && args[1] == "create":
		return runTenantCreate(ctx, getenv, stdout, args[2])
	case len(args) >= 2 && args[0] == "key" && args[1] == "create":
		return runKeyCreate(ctx, getenv, stdout, args[2:])
	}
	return errUsage
}

func runTenantCreate(ctx context.Context, getenv func(string) string, stdout io.Writer, name string) error {
	adminURL := getenv(adminURLVar)
	if adminURL == "" {
		return errors.New(adminURLVar + " is required")
	}
	ctx, cancel := context.WithTimeout(ctx, adminTimeout)
	defer cancel()
	id, err := store.CreateTenant(ctx, adminURL, name)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, pgtype.UUID{Bytes: id, Valid: true})
	return err
}

// runKeyCreate prints the key once; only its SHA-256 is stored.
func runKeyCreate(ctx context.Context, getenv func(string) string, stdout io.Writer, args []string) error {
	fs := flag.NewFlagSet("key create", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	tenant := fs.String("tenant", "", "tenant identifier")
	scopes := fs.String("scopes", "", "comma-separated scopes")
	var subject *string
	fs.Func("subject", "the only subject the key reaches", func(s string) error { subject = &s; return nil })
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return errUsage
	}
	var tenantID pgtype.UUID
	if err := tenantID.Scan(*tenant); err != nil {
		return fmt.Errorf("%w: --tenant is not a UUID", errUsage)
	}
	adminURL := getenv(adminURLVar)
	if adminURL == "" {
		return errors.New(adminURLVar + " is required")
	}
	ctx, cancel := context.WithTimeout(ctx, adminTimeout)
	defer cancel()
	key, err := store.CreateKey(ctx, adminURL, tenantID.Bytes, strings.Split(*scopes, ","), subject)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, key)
	return err
}

func runMigrate(ctx context.Context, getenv func(string) string, logger *slog.Logger) error {
	adminURL := getenv(adminURLVar)
	if adminURL == "" {
		return errors.New(adminURLVar + " is required")
	}
	ctx, cancel := context.WithTimeout(ctx, migrateTimeout)
	defer cancel()
	if err := store.Migrate(ctx, adminURL); err != nil {
		return err
	}
	logger.Info("schema migrated")
	return nil
}

func runServe(ctx context.Context, getenv func(string) string, logger *slog.Logger) error {
	cfg, err := config.Load(getenv)
	if err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	pool, err := store.OpenPool(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := ensureEmbedModel(ctx, pool, cfg); err != nil {
		return err
	}
	embedder, err := newEmbedder(cfg, logger)
	if err != nil {
		return err
	}
	chat, err := newChat(cfg, logger)
	if err != nil {
		return err
	}
	reranker, err := newReranker(cfg, logger)
	if err != nil {
		return err
	}
	// Recall retries the embedder once and writes three times
	// (docs/quality-baseline.md §4); newEmbedder checked the configuration.
	var recallEmbedder mnemo.Embedder
	if cfg.EmbedBaseURL != "" {
		recallEmbedder = mnemo.OpenAICompatibleRecallEmbedder(cfg.EmbedBaseURL, cfg.EmbedAPIKey, cfg.EmbedModel, cfg.EmbedDim)
	}
	metrics := httpapi.NewMetrics()
	mem, err := mnemo.Open(ctx, pool, mnemo.Config{
		Chat: chat, Embedder: embedder, RecallEmbedder: recallEmbedder, Reranker: reranker, Logger: logger, Observer: metrics,
		DailyExtractionTokens: cfg.DailyExtractionTokens,
	})
	if err != nil {
		return err
	}
	// The worker runs the jobs that writes queue, in this process
	// (ADR-0005). It stops after the HTTP server, whose requests with
	// ?wait=true wait for its jobs, and before the pool closes.
	workerCtx, stopWorker := context.WithCancel(context.WithoutCancel(ctx))
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		if err := mem.RunWorker(workerCtx); err != nil {
			logger.Error("worker stopped", "error", err)
		}
	}()
	defer func() {
		stopWorker()
		<-workerDone
	}()
	ready := readiness(func(ctx context.Context) error { return store.Ready(ctx, pool) }, logger)
	return serve(ctx, cfg, httpapi.Deps{Ready: ready, Memory: mem, Logger: logger, Metrics: metrics}, logger)
}

// ensureEmbedModel stops the process if the stored vectors come from another
// embedding model than the configured one, whose vectors would not compare
// with them (ADR-0006, decision 4). The fake embedder is the model "fake".
func ensureEmbedModel(ctx context.Context, pool *pgxpool.Pool, cfg config.Config) error {
	model := cfg.EmbedModel
	if cfg.EmbedBaseURL == "" {
		model = "fake"
	}
	ctx, cancel := context.WithTimeout(ctx, adminTimeout)
	defer cancel()
	return store.EnsureEmbedModel(ctx, pool, model)
}

// readiness checks the database for /readyz, which takes no credential, so
// it logs only when the answer changes: a probe loop against a database
// that is down would otherwise flood the log.
func readiness(check func(context.Context) error, logger *slog.Logger) func(context.Context) error {
	var notReady atomic.Bool
	return func(ctx context.Context) error {
		err := check(ctx)
		switch {
		case err != nil && !notReady.Swap(true):
			logger.Warn("not ready", "error", err)
		case err == nil && notReady.Swap(false):
			logger.Info("ready again")
		}
		return err
	}
}

// runMCP serves MCP over stdin and stdout, so every log line goes to
// logger, which writes to stderr; it is also made the default logger, which
// internal/mcpserver logs tool failures with.
func runMCP(ctx context.Context, getenv func(string) string, logger *slog.Logger) error {
	slog.SetDefault(logger)
	cfg, err := config.Load(getenv)
	if err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	subject := getenv(mcpSubjectVar)
	if subject == "" {
		return errors.New(mcpSubjectVar + " is required")
	}
	pool, err := store.OpenPool(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := ensureEmbedModel(ctx, pool, cfg); err != nil {
		return err
	}
	embedder, err := newEmbedder(cfg, logger)
	if err != nil {
		return err
	}
	mem, err := mnemo.Open(ctx, pool, mnemo.Config{Embedder: embedder})
	if err != nil {
		return err
	}
	err = mcpserver.New(mem.Scope(devTenant, subject)).Run(ctx, &mcp.StdioTransport{})
	if ctx.Err() != nil {
		logger.Info("stopped")
		return nil
	}
	return err
}

// newEmbedder returns the OpenAI-compatible embedder that MNEMO_EMBED_* name,
// or the deterministic fake one when MNEMO_EMBED_BASE_URL is not set.
func newEmbedder(cfg config.Config, logger *slog.Logger) (mnemo.Embedder, error) {
	if cfg.EmbedBaseURL == "" {
		logger.Warn("MNEMO_EMBED_BASE_URL is not set: embedding with the deterministic fake embedder, which is meant for tests only")
		return mnemo.FakeEmbedder(cfg.EmbedDim), nil
	}
	// mnemo.OpenAICompatibleEmbedder reports an invalid configuration only
	// when it is first called; checking it here stops the process at start.
	if _, err := provider.NewEmbedder(cfg.EmbedBaseURL, cfg.EmbedAPIKey, cfg.EmbedModel, cfg.EmbedDim); err != nil {
		return nil, fmt.Errorf("MNEMO_EMBED_*: %w", err)
	}
	warnPlainHTTP(logger, "MNEMO_EMBED_BASE_URL", cfg.EmbedBaseURL, cfg.EmbedAPIKey)
	return mnemo.OpenAICompatibleEmbedder(cfg.EmbedBaseURL, cfg.EmbedAPIKey, cfg.EmbedModel, cfg.EmbedDim), nil
}

// newChat returns the OpenAI-compatible chat model that MNEMO_LLM_* name,
// which extracts facts, or nil, which keeps episodes only, when
// MNEMO_LLM_BASE_URL is not set.
func newChat(cfg config.Config, logger *slog.Logger) (mnemo.ChatModel, error) {
	if cfg.ChatBaseURL == "" {
		return nil, nil
	}
	// As with the embedder, an invalid configuration stops the process at start.
	if _, err := provider.NewChat(cfg.ChatBaseURL, cfg.ChatAPIKey, cfg.ChatModel); err != nil {
		return nil, fmt.Errorf("MNEMO_LLM_*: %w", err)
	}
	warnPlainHTTP(logger, "MNEMO_LLM_BASE_URL", cfg.ChatBaseURL, cfg.ChatAPIKey)
	return mnemo.OpenAICompatibleChat(cfg.ChatBaseURL, cfg.ChatAPIKey, cfg.ChatModel), nil
}

// newReranker returns the reranker of MNEMO_RERANK_URL, or nil, which
// degrades every recall that asks for one, when it is not set.
func newReranker(cfg config.Config, logger *slog.Logger) (mnemo.Reranker, error) {
	if cfg.RerankURL == "" {
		return nil, nil
	}
	// As with the embedder, an invalid configuration stops the process at start.
	if _, err := provider.NewReranker(cfg.RerankURL, cfg.RerankAPIKey); err != nil {
		return nil, fmt.Errorf("MNEMO_RERANK_*: %w", err)
	}
	warnPlainHTTP(logger, "MNEMO_RERANK_URL", cfg.RerankURL, cfg.RerankAPIKey)
	return mnemo.HTTPReranker(cfg.RerankURL, cfg.RerankAPIKey), nil
}

func serve(ctx context.Context, cfg config.Config, deps httpapi.Deps, logger *slog.Logger) error {
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", cfg.ListenAddr)
	if err != nil {
		return err
	}
	if !isLoopback(ln.Addr()) {
		logger.Warn("listening on a non-loopback address over plain HTTP: API keys travel unencrypted unless a proxy in front of mnemo terminates TLS", "addr", ln.Addr().String())
	}
	srv := &http.Server{
		Handler:           httpapi.NewServer(deps),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	logger.Info("serving", "addr", ln.Addr().String(), "config", cfg)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	logger.Info("stopped")
	return nil
}

// warnPlainHTTP warns that the API key of a provider travels unencrypted:
// plain http is allowed for a model served on the same machine or in the
// same Compose network, but beyond loopback anyone on the path reads the key
// (TH-10).
func warnPlainHTTP(logger *slog.Logger, variable, baseURL, apiKey string) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "http" || apiKey == "" {
		return
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); host == "localhost" || ip != nil && ip.IsLoopback() {
		return
	}
	logger.Warn("provider base URL uses plain http; the API key is sent unencrypted", "variable", variable, "host", host)
}

func isLoopback(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	return ok && tcp.IP.IsLoopback()
}
