//go:build integration

package httpapi_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DrewGGM/mnemo/internal/store/storetest"
)

func post(t *testing.T, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return send(t, "127.0.0.1:8080", "application/json", path, body)
}

// send posts body to path with the Host and Content-Type headers given and
// a read and write key of a tenant of the test's own.
func send(t *testing.T, host, contentType, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	key := storetest.Key(t, storetest.Tenant(t), "", "read", "write")
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
	req.Host = host
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+key)
	newServer(t, nil).handler.ServeHTTP(rec, req)
	return rec
}

func TestEpisodes_BodyOver1MiBReturns413(t *testing.T) {
	body := `{"subject":"s","messages":[{"role":"user","content":"` + strings.Repeat("a", 1<<20) + `"}]}`
	rec := post(t, "/v1/episodes", body)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusRequestEntityTooLarge)
	}
	if code := errorCode(t, rec); code != "PAYLOAD_TOO_LARGE" {
		t.Errorf("error code = %q, want PAYLOAD_TOO_LARGE", code)
	}
}

func TestEpisodes_MalformedJSONReturns422(t *testing.T) {
	for _, path := range []string{"/v1/episodes", "/v1/recall"} {
		rec := post(t, path, `{"subject":`)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("POST %s status = %d, want %d", path, rec.Code, http.StatusUnprocessableEntity)
			continue
		}
		if code := errorCode(t, rec); code != "VALIDATION_FAILED" {
			t.Errorf("POST %s error code = %q, want VALIDATION_FAILED", path, code)
		}
	}
}

func TestEpisodes_InvalidMessageReturns422(t *testing.T) {
	rec := post(t, "/v1/episodes",
		`{"subject":"s","session_id":"s-1","messages":[{"role":"summary","content":"x","occurred_at":"2026-03-10T15:04:00Z"}]}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusUnprocessableEntity)
	}
	if code := errorCode(t, rec); code != "VALIDATION_FAILED" {
		t.Errorf("error code = %q, want VALIDATION_FAILED", code)
	}
}

func TestRecall_EmptyQueryReturns422(t *testing.T) {
	rec := post(t, "/v1/recall", `{"subject":"s","query":"","max_tokens":100}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusUnprocessableEntity)
	}
	if code := errorCode(t, rec); code != "VALIDATION_FAILED" {
		t.Errorf("error code = %q, want VALIDATION_FAILED", code)
	}
}

// A web page can send a cross-origin POST without a CORS preflight only as
// text/plain, form data or multipart (TH-3).
func TestEpisodes_NonJSONContentTypeReturns415(t *testing.T) {
	body := `{"subject":"s","session_id":"s-1","messages":[{"role":"user","content":"x","occurred_at":"2026-03-10T15:04:00Z"}]}`
	for _, path := range []string{"/v1/episodes", "/v1/recall"} {
		for _, contentType := range []string{"", "text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x"} {
			rec := send(t, "127.0.0.1:8080", contentType, path, body)
			if rec.Code != http.StatusUnsupportedMediaType {
				t.Errorf("POST %s with %q: status = %d, want %d", path, contentType, rec.Code, http.StatusUnsupportedMediaType)
				continue
			}
			if code := errorCode(t, rec); code != "UNSUPPORTED_MEDIA_TYPE" {
				t.Errorf("POST %s with %q: error code = %q, want UNSUPPORTED_MEDIA_TYPE", path, contentType, code)
			}
		}
	}
}

func TestEpisodes_JSONWithParametersIsAccepted(t *testing.T) {
	rec := send(t, "127.0.0.1:8080", "Application/JSON; charset=utf-8", "/v1/recall", `{"subject":"s","query":"","max_tokens":100}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want %d (past the media type check)", rec.Code, http.StatusUnprocessableEntity)
	}
}

func TestServer_LoopbackHostsAreAccepted(t *testing.T) {
	for _, host := range []string{"127.0.0.1:8080", "localhost:8080", "LOCALHOST", "[::1]:8080", "[::1]", "127.0.0.1"} {
		rec := send(t, host, "application/json", "/v1/recall", `{"subject":"s","query":"","max_tokens":100}`)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("Host %q: status = %d, want %d (past the Host check)", host, rec.Code, http.StatusUnprocessableEntity)
		}
	}
}
