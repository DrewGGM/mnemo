//go:build integration

package httpapi_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo"
	"github.com/DrewGGM/mnemo/internal/httpapi"
	"github.com/DrewGGM/mnemo/internal/store/storetest"
)

// chatWithAnswer extracts the same answer from every batch, or fails if the
// answer is empty.
type chatWithAnswer string

func (c chatWithAnswer) Complete(context.Context, mnemo.ChatRequest) (mnemo.ChatResponse, error) {
	if c == "" {
		return mnemo.ChatResponse{}, errors.New("chatWithAnswer: no answer")
	}
	return mnemo.ChatResponse{Text: string(c)}, nil
}

// oneFact is an extractor answer with one fact from the first message.
const oneFact = `{"facts":[{"subject":"user","predicate":"lives_in","object":"Medellin","object_is_entity":true,
	"statement":"The user lives in Medellin","valid_from":"","valid_to":"","confidence":0.9,"source_seq":[1]}]}`

// server is the service, logging into its own buffer. Without a chat model
// it uses the shared development database. With one, it uses a database of
// its own, adminURL, in which its worker runs the extraction jobs: the
// worker claims jobs of every tenant of its database (ADR-0007, decision 2).
type server struct {
	handler  http.Handler
	log      *bytes.Buffer
	adminURL string
}

func newServer(t *testing.T, chat mnemo.ChatModel) server {
	t.Helper()
	return serverWith(t, mnemo.Config{Chat: chat, Embedder: mnemo.FakeEmbedder(1024)}, func(d httpapi.Deps) httpapi.Deps { return d })
}

// stoppedServer is newServer with the clock of its rate limiters stopped.
func stoppedServer(t *testing.T) server {
	t.Helper()
	at := time.Date(2026, 3, 10, 15, 4, 0, 0, time.UTC)
	return serverWith(t, mnemo.Config{Embedder: mnemo.FakeEmbedder(1024)}, func(d httpapi.Deps) httpapi.Deps { return httpapi.Stopped(d, at) })
}

func serverWith(t *testing.T, cfg mnemo.Config, adjust func(httpapi.Deps) httpapi.Deps) server {
	t.Helper()
	var s server
	appURL := storetest.AppURL()
	if cfg.Chat != nil {
		appURL, s.adminURL = storetest.IsolatedDB(t)
	}
	pool, err := pgxpool.New(t.Context(), appURL)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	s.log = new(bytes.Buffer)
	cfg.Logger = slog.New(slog.NewJSONHandler(s.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mem, err := mnemo.Open(t.Context(), pool, cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if s.adminURL != "" {
		runWorker(t, mem)
	}
	s.handler = httpapi.NewServer(adjust(httpapi.Deps{Memory: mem, Logger: cfg.Logger}))
	return s
}

// runWorker runs the worker of mem until the test ends.
func runWorker(t *testing.T, mem *mnemo.Memory) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = mem.RunWorker(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
}

// tenant creates a tenant in the server's database.
func (s server) tenant(t *testing.T) [16]byte {
	t.Helper()
	if s.adminURL == "" {
		return storetest.Tenant(t)
	}
	return storetest.TenantIn(t, s.adminURL)
}

// key creates a key of tenant in the server's database, bound to subject
// unless it is "".
func (s server) key(t *testing.T, tenant [16]byte, subject string, scopes ...string) string {
	t.Helper()
	if s.adminURL == "" {
		return storetest.Key(t, tenant, subject, scopes...)
	}
	return storetest.KeyIn(t, s.adminURL, tenant, subject, scopes...)
}

func (s server) do(t *testing.T, key, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	s.handler.ServeHTTP(rec, req)
	return rec
}

func newSubject(t *testing.T) string {
	t.Helper()
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "test-" + hex.EncodeToString(b)
}

func episodesBody(subject string) string {
	return `{"subject":"` + subject + `","session_id":"s-1","messages":[{"role":"user","content":"I moved to Medellin","occurred_at":"2026-03-10T15:04:00Z"}]}`
}

func recallBody(subject string) string {
	return `{"subject":"` + subject + `","query":"Medellin","max_tokens":500}`
}

func wantStatus(t *testing.T, rec *httptest.ResponseRecorder, what string, status int, code string) {
	t.Helper()
	if rec.Code != status {
		t.Errorf("%s: status = %d, want %d (body %s)", what, rec.Code, status, rec.Body)
		return
	}
	if code != "" {
		if got := errorCode(t, rec); got != code {
			t.Errorf("%s: error code = %q, want %q", what, got, code)
		}
	}
}

func TestAuth_ValidKeyReachesTheRoutes(t *testing.T) {
	s := newServer(t, nil)
	key := storetest.Key(t, storetest.Tenant(t), "", "read", "write")
	subject := newSubject(t)
	wantStatus(t, s.do(t, key, http.MethodPost, "/v1/episodes", episodesBody(subject)), "POST /v1/episodes", http.StatusAccepted, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/recall", strings.NewReader(recallBody(subject)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "bearer "+key) // the scheme is case-insensitive (RFC 9110 §11.1)
	s.handler.ServeHTTP(rec, req)
	wantStatus(t, rec, "POST /v1/recall with scheme bearer", http.StatusOK, "")
}

func TestAuth_KeyWithoutTheRouteScopeReturns403(t *testing.T) {
	s := newServer(t, nil)
	tenant := storetest.Tenant(t)
	readOnly, writeOnly := storetest.Key(t, tenant, "", "read"), storetest.Key(t, tenant, "", "write", "admin")
	subject := newSubject(t)
	wantStatus(t, s.do(t, readOnly, http.MethodPost, "/v1/episodes", episodesBody(subject)), "read key, POST /v1/episodes", http.StatusForbidden, "FORBIDDEN")
	wantStatus(t, s.do(t, writeOnly, http.MethodPost, "/v1/recall", recallBody(subject)), "write key, POST /v1/recall", http.StatusForbidden, "FORBIDDEN")
	wantStatus(t, s.do(t, writeOnly, http.MethodGet, v1Routes[2].path, ""), "write key, GET /v1/facts/{id}", http.StatusForbidden, "FORBIDDEN")
}

func TestAuth_KeyBoundToSubjectRefusesAnotherSubject(t *testing.T) {
	s := newServer(t, nil)
	bound, other := newSubject(t), newSubject(t)
	key := storetest.Key(t, storetest.Tenant(t), bound, "read", "write")
	wantStatus(t, s.do(t, key, http.MethodPost, "/v1/episodes", episodesBody(other)), "POST /v1/episodes for another subject", http.StatusForbidden, "FORBIDDEN")
	wantStatus(t, s.do(t, key, http.MethodPost, "/v1/recall", recallBody(other)), "POST /v1/recall for another subject", http.StatusForbidden, "FORBIDDEN")
	wantStatus(t, s.do(t, key, http.MethodPost, "/v1/episodes", episodesBody(bound)), "POST /v1/episodes for its subject", http.StatusAccepted, "")
	wantStatus(t, s.do(t, key, http.MethodPost, "/v1/recall", recallBody(bound)), "POST /v1/recall for its subject", http.StatusOK, "")
}

// storeFact writes one episode of subject with key, waiting for the
// extraction of oneFact, and returns the identifier of that fact.
func storeFact(t *testing.T, s server, key, subject string) string {
	t.Helper()
	wantStatus(t, s.do(t, key, http.MethodPost, "/v1/episodes?wait=true", episodesBody(subject)), "POST /v1/episodes?wait=true", http.StatusOK, "")
	rec := s.do(t, key, http.MethodPost, "/v1/recall",
		`{"subject":"`+subject+`","query":"Medellin","max_tokens":500,"sources":["facts.vector"]}`)
	var got struct {
		Facts []struct {
			ID string `json:"id"`
		} `json:"facts"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil || len(got.Facts) != 1 {
		t.Fatalf("recall of the stored fact: %d facts, %v; want 1", len(got.Facts), err)
	}
	return got.Facts[0].ID
}

func TestFR19_OtherTenantFactIsNotFound(t *testing.T) {
	s := newServer(t, chatWithAnswer(oneFact))
	owner := s.key(t, s.tenant(t), "", "read", "write")
	id := storeFact(t, s, owner, newSubject(t))
	wantStatus(t, s.do(t, owner, http.MethodGet, "/v1/facts/"+id, ""), "the owner's GET /v1/facts/{id}", http.StatusOK, "")

	intruder := s.key(t, s.tenant(t), "", "read", "write")
	theirs := s.do(t, intruder, http.MethodGet, "/v1/facts/"+id, "")
	missing := s.do(t, intruder, http.MethodGet, v1Routes[2].path, "")
	wantStatus(t, missing, "GET of an identifier that does not exist", http.StatusNotFound, "")
	if theirs.Code != missing.Code || theirs.Body.String() != missing.Body.String() ||
		theirs.Header().Get("Content-Type") != missing.Header().Get("Content-Type") {
		t.Errorf("another tenant's fact: %d %q, want the response to a missing one: %d %q",
			theirs.Code, theirs.Body, missing.Code, missing.Body)
	}
	if code := errorCode(t, missing); code != "NOT_FOUND" {
		t.Errorf("error code = %q, want NOT_FOUND", code)
	}
}

func TestAuth_KeyBoundToSubjectCannotReadAnotherSubjectsFact(t *testing.T) {
	s := newServer(t, chatWithAnswer(oneFact))
	tenant := s.tenant(t)
	id := storeFact(t, s, s.key(t, tenant, "", "read", "write"), newSubject(t))
	bound := s.key(t, tenant, newSubject(t), "read")
	wantStatus(t, s.do(t, bound, http.MethodGet, "/v1/facts/"+id, ""), "GET of another subject's fact", http.StatusNotFound, "NOT_FOUND")
}

func TestAuth_KeyNeverLogged(t *testing.T) {
	// Every extraction attempt fails and is logged; the first one ends
	// within the shortened wait.
	s := serverWith(t, mnemo.Config{Chat: chatWithAnswer(""), Embedder: mnemo.FakeEmbedder(1024)},
		func(d httpapi.Deps) httpapi.Deps { return httpapi.WithExtractionWait(d, time.Second) })
	tenant := s.tenant(t)
	key := s.key(t, tenant, "", "read", "write")
	readOnly := s.key(t, tenant, "", "read")
	subject := newSubject(t)
	s.do(t, key, http.MethodPost, "/v1/episodes?wait=true", episodesBody(subject))
	s.do(t, key, http.MethodPost, "/v1/recall", recallBody(subject))
	s.do(t, readOnly, http.MethodPost, "/v1/episodes", episodesBody(subject))
	s.do(t, key[:len(key)-1]+"_", http.MethodPost, "/v1/recall", recallBody(subject))
	if s.log.Len() == 0 {
		t.Fatal("nothing was logged, so the check below would pass vacuously")
	}
	for _, k := range []string{key, readOnly} {
		if secret := k[len("mnemo_12345678_"):]; strings.Contains(s.log.String(), secret) {
			t.Errorf("the log contains the secret of a key:\n%s", s.log)
		}
	}
}

// The bucket of failed authentications of an address never refuses a valid
// key from that address: behind a proxy every client shares one address.
func TestLimits_FailuresDoNotBlockAValidKey(t *testing.T) {
	s := stoppedServer(t)
	key := storetest.Key(t, storetest.Tenant(t), "", "read", "write")
	for range 30 {
		s.do(t, "mnemo_bad", http.MethodPost, "/v1/recall", recallBody(newSubject(t)))
	}
	wantStatus(t, s.do(t, "mnemo_bad", http.MethodPost, "/v1/recall", recallBody(newSubject(t))),
		"a failure past the bucket", http.StatusTooManyRequests, "RATE_LIMITED")
	wantStatus(t, s.do(t, key, http.MethodPost, "/v1/recall", recallBody(newSubject(t))),
		"a valid key from the same address", http.StatusOK, "")
}

// The key's bucket counts every request it authenticates, so a key that
// lacks the route's scope gets 403 until the bucket is empty, then 429.
func TestLimits_KeyOverItsRateReturns429OverHTTP(t *testing.T) {
	s := stoppedServer(t)
	key := storetest.Key(t, storetest.Tenant(t), "", "read")
	subject := newSubject(t)
	for i := range 100 {
		if rec := s.do(t, key, http.MethodPost, "/v1/episodes", episodesBody(subject)); rec.Code != http.StatusForbidden {
			t.Fatalf("request %d of a read key on a write route: status = %d, want 403", i+1, rec.Code)
		}
	}
	rec := s.do(t, key, http.MethodPost, "/v1/recall", recallBody(subject))
	if rec.Header().Get("Retry-After") == "" {
		t.Error("the 429 has no Retry-After")
	}
	wantStatus(t, rec, "the request after the burst", http.StatusTooManyRequests, "RATE_LIMITED")
}
