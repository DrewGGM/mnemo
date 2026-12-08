package httpapi_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo"
	"github.com/DrewGGM/mnemo/internal/httpapi"
)

// memoryWithoutDatabase never reaches PostgreSQL: pgxpool dials lazily and
// every request here fails before storage or at its first query.
func memoryWithoutDatabase(t *testing.T) *mnemo.Memory {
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

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	return body.Error.Code
}

// wellFormedKey has the shape of a key, and no database holds it.
const wellFormedKey = "mnemo_0123abcd_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

// v1Routes are the /v1 routes with a body that would pass validation.
var v1Routes = []struct{ method, path, body string }{
	{http.MethodPost, "/v1/episodes", `{"subject":"s","session_id":"s-1","messages":[{"role":"user","content":"x","occurred_at":"2026-03-10T15:04:00Z"}]}`},
	{http.MethodPost, "/v1/recall", `{"subject":"s","query":"x","max_tokens":100}`},
	{http.MethodGet, "/v1/facts/0b5f3c1e-8a52-4f0e-9d61-3f1c2a7b9e40", ""},
}

// serveWith sends one request with the Authorization header given, if any,
// to a server over mem.
func serveWith(t *testing.T, mem *mnemo.Memory, method, path, authorization, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	req.Host = "127.0.0.1:8080"
	req.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	httpapi.NewServer(httpapi.Deps{Memory: mem}).ServeHTTP(rec, req)
	return rec
}

func TestAuth_MissingOrMalformedCredentialReturns401(t *testing.T) {
	mem := memoryWithoutDatabase(t)
	for _, route := range v1Routes {
		for _, authorization := range []string{"", "Basic dXNlcjpwYXNz", "Bearer", "Bearer ", "Bearer mnemo_short",
			"Token " + wellFormedKey, wellFormedKey} {
			rec := serveWith(t, mem, route.method, route.path, authorization, route.body)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s %s with Authorization %q: status = %d, want 401", route.method, route.path, authorization, rec.Code)
				continue
			}
			if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
				t.Errorf("%s %s: WWW-Authenticate = %q, want Bearer", route.method, route.path, got)
			}
			if code := errorCode(t, rec); code != "UNAUTHENTICATED" {
				t.Errorf("%s %s: error code = %q, want UNAUTHENTICATED", route.method, route.path, code)
			}
		}
	}
}

// The key cannot be checked without the database, so the request is not
// refused as unauthenticated but as unavailable, and may be retried. The
// server here has no Logger, so this also covers that a nil Logger does not
// break the error envelope.
func TestAuth_StorageUnavailableReturns503(t *testing.T) {
	mem := memoryWithoutDatabase(t)
	for _, route := range v1Routes {
		rec := serveWith(t, mem, route.method, route.path, "Bearer "+wellFormedKey, route.body)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s status = %d, want 503", route.method, route.path, rec.Code)
			continue
		}
		if code := errorCode(t, rec); code != "UNAVAILABLE" {
			t.Errorf("%s %s error code = %q, want UNAVAILABLE", route.method, route.path, code)
		}
	}
}

// A page that rebinds its own DNS name to 127.0.0.1 is same-origin with the
// service, but its requests carry its own name as Host (TH-3). The Host is
// checked before the key, so no request here needs one.
func TestServer_NonLoopbackHostReturns421(t *testing.T) {
	handler := httpapi.NewServer(httpapi.Deps{Memory: memoryWithoutDatabase(t)})
	for _, host := range []string{"attacker.example:8080", "attacker.example", "192.168.1.10:8080", "127.0.0.1.attacker.example", ""} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/recall", strings.NewReader(`{"subject":"s","query":"x","max_tokens":100}`))
		req.Host = host
		req.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusMisdirectedRequest {
			t.Errorf("Host %q: status = %d, want %d", host, rec.Code, http.StatusMisdirectedRequest)
			continue
		}
		if code := errorCode(t, rec); code != "MISDIRECTED_REQUEST" {
			t.Errorf("Host %q: error code = %q, want MISDIRECTED_REQUEST", host, code)
		}
	}
}
