package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo"
)

// pendingRoutes are in api/openapi.yaml and not served yet, each with the
// task that serves it. The list is empty when M3 closes (T-031).
var pendingRoutes = map[string]string{
	"GET /metrics":                            "T-016",
	"GET /v1/jobs/{id}":                       "T-015",
	"GET /v1/usage":                           "T-016",
	"GET /v1/subjects/{subject}/facts":        "T-020",
	"GET /v1/subjects/{subject}/timeline":     "T-020",
	"POST /v1/facts/{id}/retract":             "T-028",
	"POST /v1/facts/{id}/release":             "T-025",
	"POST /v1/subjects/{subject}/consolidate": "T-026",
	"POST /v1/subjects/{subject}/forget":      "T-027",
	"GET /v1/subjects/{subject}/export":       "T-028",
	"DELETE /v1/subjects/{subject}":           "T-028",
}

type openAPIOperation struct {
	Scope    string            `json:"x-mnemo-scope"`
	Task     string            `json:"x-mnemo-task"`
	Security []json.RawMessage `json:"security"`
}

// contractRoutes reads the operations of api/openapi.yaml, keyed by
// "METHOD /path".
func contractRoutes(t *testing.T) map[string]openAPIOperation {
	t.Helper()
	b, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatalf("read the contract: %v", err)
	}
	var doc struct {
		Paths map[string]map[string]openAPIOperation `json:"paths"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("api/openapi.yaml is not JSON: %v", err)
	}
	ops := make(map[string]openAPIOperation)
	for path, methods := range doc.Paths {
		for method, op := range methods {
			ops[strings.ToUpper(method)+" "+path] = op
		}
	}
	return ops
}

func TestContract_RoutesMatchOpenAPI(t *testing.T) {
	ops := contractRoutes(t)
	served := make(map[string]bool)
	for _, rt := range (Deps{}).routes() {
		name := rt.method + " " + rt.pattern
		served[name] = true
		if op, ok := ops[name]; !ok {
			t.Errorf("%s is served but not in api/openapi.yaml", name)
		} else {
			checkServed(t, name, rt, op)
		}
	}
	for name, op := range ops {
		if !served[name] && (pendingRoutes[name] == "" || op.Task != pendingRoutes[name]) {
			t.Errorf("%s is not served: list it as pending with the task of its x-mnemo-task, %q", name, op.Task)
		}
	}
	for name := range pendingRoutes {
		if _, ok := ops[name]; !ok {
			t.Errorf("pending route %s is not in api/openapi.yaml", name)
		}
	}
}

// checkServed compares a served route with its operation in the contract.
func checkServed(t *testing.T, name string, rt route, op openAPIOperation) {
	t.Helper()
	switch {
	case pendingRoutes[name] != "" || op.Task != "":
		t.Errorf("%s is served and still marked as pending", name)
	case op.Scope != rt.scope:
		t.Errorf("%s: scope %q in the contract, %q in the route table", name, op.Scope, rt.scope)
	case rt.scope == "" && (op.Security == nil || len(op.Security) != 0):
		t.Errorf("%s takes no credential, so the contract must declare security: []", name)
	case rt.scope != "" && op.Security != nil && len(op.Security) == 0:
		t.Errorf("%s needs a credential, but the contract declares security: []", name)
	}
}

func TestContract_ErrorCodesMatchOpenAPI(t *testing.T) {
	b, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatalf("read the contract: %v", err)
	}
	var doc struct {
		Components struct {
			Schemas struct {
				ErrorEnvelope struct {
					Properties struct {
						Error struct {
							Properties struct {
								Code struct {
									Enum []string `json:"enum"`
								} `json:"code"`
							} `json:"properties"`
						} `json:"error"`
					} `json:"properties"`
				} `json:"ErrorEnvelope"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("api/openapi.yaml is not JSON: %v", err)
	}
	codes := doc.Components.Schemas.ErrorEnvelope.Properties.Error.Properties.Code.Enum
	// The codes of docs/architecture.md §7.
	want := []string{"UNAUTHENTICATED", "FORBIDDEN", "NOT_FOUND", "IDEMPOTENCY_CONFLICT", "EPISODE_CONFLICT",
		"INVALID_STATE", "PAYLOAD_TOO_LARGE", "UNSUPPORTED_MEDIA_TYPE", "VALIDATION_FAILED", "INVALID_OCCURRED_AT",
		"RATE_LIMITED", "INTERNAL", "UNAVAILABLE"}
	if !slices.Equal(codes, want) {
		t.Errorf("error codes in the contract = %v, want %v", codes, want)
	}
}

func TestReadyz_ReturnsOKWhenReady(t *testing.T) {
	rec := httptest.NewRecorder()
	NewServer(Deps{Ready: func(context.Context) error { return nil }}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
}

func TestReadyz_Returns503WhenNotReady(t *testing.T) {
	const sentinel = "sentinel-5f2c: connection refused at 10.0.0.7"
	rec := httptest.NewRecorder()
	ready := func(context.Context) error { return errors.New(sentinel) }
	NewServer(Deps{Ready: ready}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
	if body := rec.Body.String(); body != "not ready\n" {
		t.Errorf("body = %q, want %q", body, "not ready\n")
	}
}

// lazyMemory is a Memory whose pool never connects: every request here is
// answered before storage.
func lazyMemory(t *testing.T) *mnemo.Memory {
	t.Helper()
	pool, err := pgxpool.New(t.Context(), "postgres://nobody@127.0.0.1:1/none?connect_timeout=1")
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	mem, err := mnemo.Open(t.Context(), pool, mnemo.Config{Embedder: mnemo.FakeEmbedder(1024)})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return mem
}

// call sends body to the handler of a route as an authenticated principal,
// skipping authenticate, which needs the database.
func call(t *testing.T, handler func(Deps) http.HandlerFunc, body string) *httptest.ResponseRecorder {
	t.Helper()
	d := Deps{Memory: lazyMemory(t), Logger: slog.New(slog.DiscardHandler)}
	req := httptest.NewRequestWithContext(context.WithValue(t.Context(), principalKey{}, mnemo.Principal{}),
		http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler(d)(rec, req)
	return rec
}

func postEpisodes(d Deps) http.HandlerFunc { return d.postEpisodes }
func postRecall(d Deps) http.HandlerFunc   { return d.postRecall }

func wantError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var body errorBody
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode the error envelope: %v", err)
	}
	if rec.Code != status || body.Error.Code != code {
		t.Errorf("got %d %s (%q), want %d %s", rec.Code, body.Error.Code, body.Error.Message, status, code)
	}
}

func messages(n int, content string, occurredAt time.Time) string {
	msg := fmt.Sprintf(`{"role":"user","content":%q,"occurred_at":%q}`, content, occurredAt.Format(time.RFC3339))
	return `{"subject":"s","session_id":"s-1","messages":[` + strings.TrimSuffix(strings.Repeat(msg+",", n), ",") + `]}`
}

var (
	past   = time.Date(2026, 3, 10, 15, 4, 0, 0, time.UTC)
	future = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
)

// TestValidate_Limits covers each limit of the HTTP boundary (TH-11). A
// request that passes validation reaches storage, which lazyMemory cannot
// reach, so it is answered 503.
func TestValidate_Limits(t *testing.T) {
	for _, c := range []struct {
		name    string
		handler func(Deps) http.HandlerFunc
		body    string
		status  int
		code    string
	}{
		{"message over 32 KiB", postEpisodes, messages(1, strings.Repeat("a", 32769), past), 413, "PAYLOAD_TOO_LARGE"},
		{"message of 32 KiB", postEpisodes, messages(1, strings.Repeat("a", 32768), past), 503, "UNAVAILABLE"},
		// 40 messages of 30,000 bytes: each under the message limit.
		{"body over 1 MiB", postEpisodes, messages(40, strings.Repeat("a", 30000), past), 413, "PAYLOAD_TOO_LARGE"},
		{"201 messages", postEpisodes, messages(201, "x", past), 422, "VALIDATION_FAILED"},
		{"occurred_at more than 24 h ahead", postEpisodes, messages(1, "x", future), 422, "INVALID_OCCURRED_AT"},
		{"occurred_at without a zone", postEpisodes,
			`{"subject":"s","messages":[{"role":"user","content":"x","occurred_at":"2026-03-10T15:04:00"}]}`, 422, "VALIDATION_FAILED"},
		{"max_tokens 16001", postRecall, `{"subject":"s","query":"x","max_tokens":16001}`, 422, "VALIDATION_FAILED"},
		{"max_tokens 16000", postRecall, `{"subject":"s","query":"x","max_tokens":16000}`, 503, "UNAVAILABLE"},
		{"seqs not consecutive", postEpisodes, `{"subject":"s","messages":[{"seq":1,"role":"user","content":"x"},{"seq":3,"role":"user","content":"y"}]}`, 422, "VALIDATION_FAILED"},
		{"seq in some messages only", postEpisodes, `{"subject":"s","messages":[{"seq":1,"role":"user","content":"x"},{"role":"user","content":"y"}]}`, 422, "VALIDATION_FAILED"},
		{"seq over int4", postEpisodes, `{"subject":"s","messages":[{"seq":2147483648,"role":"user","content":"x"}]}`, 422, "VALIDATION_FAILED"},
		{"seq 0", postEpisodes, `{"subject":"s","messages":[{"seq":0,"role":"user","content":"x"}]}`, 422, "VALIDATION_FAILED"},
		{"max_tokens 0", postRecall, `{"subject":"s","query":"x","max_tokens":0}`, 422, "VALIDATION_FAILED"},
		{"query over 32 KiB", postRecall, `{"subject":"s","query":"` + strings.Repeat("q", 32769) + `"}`, 422, "VALIDATION_FAILED"},
		{"query with NUL", postRecall, `{"subject":"s","query":"a\u0000b"}`, 422, "VALIDATION_FAILED"},
		{"two JSON values", postRecall, `{"subject":"s","query":"x"}{"subject":"t"}`, 422, "VALIDATION_FAILED"},
		{"data after the JSON value", postRecall, `{"subject":"s","query":"x"} x`, 422, "VALIDATION_FAILED"},
	} {
		t.Run(c.name, func(t *testing.T) { wantError(t, call(t, c.handler, c.body), c.status, c.code) })
	}
}

func TestValidate_BodyOver1MiBNamesTheBodyLimit(t *testing.T) {
	rec := call(t, postEpisodes, messages(40, strings.Repeat("a", 30000), past))
	if !strings.Contains(rec.Body.String(), "request body exceeds 1 MiB") {
		t.Errorf("413 of a body over 1 MiB = %s, want the body limit named", rec.Body)
	}
}

func TestValidate_OccurredAtBoundaryIs24hAhead(t *testing.T) {
	at := func(d time.Duration) episodesRequest {
		return episodesRequest{Messages: []messageJSON{{Content: "x", OccurredAt: past.Add(d)}}}
	}
	if err := validateEpisodes(at(maxFutureSkew), past); err != nil {
		t.Errorf("occurred_at 24 h ahead: %v, want accepted", err)
	}
	if err := validateEpisodes(at(maxFutureSkew+time.Nanosecond), past); err == nil {
		t.Error("occurred_at 24 h and 1 ns ahead was accepted")
	}
}

func TestValidate_UnknownFieldIsNamedAndCut(t *testing.T) {
	rec := call(t, postRecall, `{"subject":"s","query":"x","as_of":"2026-05-01T00:00:00Z"}`)
	if !strings.Contains(rec.Body.String(), `\"as_of\"`) {
		t.Errorf("the message does not name the unknown field: %s", rec.Body)
	}
	wantError(t, rec, http.StatusUnprocessableEntity, "VALIDATION_FAILED")
	long := call(t, postRecall, `{"subject":"s","query":"x","`+strings.Repeat("f", 5000)+`":1}`)
	if n := long.Body.Len(); n > 300 {
		t.Errorf("the 422 of a 5,000-byte field name is %d bytes long, want it cut", n)
	}
}

func TestErrors_InternalErrorHidesItsText(t *testing.T) {
	cause := errors.New(`ERROR: relation "facts" does not exist (SQLSTATE 42P01) at C:\src\mnemo\internal\store\facts.go:93 goroutine 7 [running]`)
	var log strings.Builder
	d := Deps{Logger: slog.New(slog.NewTextHandler(&log, nil))}
	rec := httptest.NewRecorder()
	d.fail(rec, httptest.NewRequest(http.MethodPost, "/v1/recall", nil), fmt.Errorf("search: %w", cause))
	for _, leak := range []string{"relation", "SQLSTATE", "facts.go", `C:\src`, "goroutine"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Errorf("the response contains %q: %s", leak, rec.Body)
		}
	}
	if !strings.Contains(log.String(), "42P01") {
		t.Error("the cause was not logged")
	}
	wantError(t, rec, http.StatusInternalServerError, "INTERNAL")
}

func TestErrors_DomainErrorsMapToTheirCodes(t *testing.T) {
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{fmt.Errorf("%w: query is empty", mnemo.ErrInvalidInput), http.StatusUnprocessableEntity, "VALIDATION_FAILED"},
		{fmt.Errorf("fact: %w", mnemo.ErrNotFound), http.StatusNotFound, "NOT_FOUND"},
		{fmt.Errorf("search: %w", mnemo.ErrUnavailable), http.StatusServiceUnavailable, "UNAVAILABLE"},
		{validationFailed("max_tokens must be between 1 and %d", maxRecallTokens), http.StatusUnprocessableEntity, "VALIDATION_FAILED"},
	} {
		rec := httptest.NewRecorder()
		WriteError(rec, c.err)
		wantError(t, rec, c.status, c.code)
	}
}

func TestErrors_ResponsesAreNotCachedOrSniffed(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteError(rec, mnemo.ErrNotFound)
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
}
