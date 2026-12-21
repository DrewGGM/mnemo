//go:build integration

package httpapi_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DrewGGM/mnemo"
	"github.com/DrewGGM/mnemo/internal/httpapi"
	"github.com/DrewGGM/mnemo/internal/store/storetest"
)

// meteredServer is newServer whose Memory reports to the Metrics that
// /metrics serves, as in mnemo serve.
func meteredServer(t *testing.T) (server, *httpapi.Metrics) {
	t.Helper()
	m := httpapi.NewMetrics()
	s := serverWith(t, mnemo.Config{Embedder: mnemo.FakeEmbedder(1024), Observer: m},
		func(d httpapi.Deps) httpapi.Deps { d.Metrics = m; return d })
	return s, m
}

// scrape reads /metrics without a credential.
func scrape(t *testing.T, s server) string {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("GET /metrics = %d %q, want 200 in the text format", rec.Code, rec.Header().Get("Content-Type"))
	}
	return rec.Body.String()
}

func wantLines(t *testing.T, body string, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if !strings.Contains("\n"+body, "\n"+line+"\n") {
			t.Errorf("/metrics lacks the line %q", line)
		}
	}
}

func TestMetrics_ReadableWithoutCredential(t *testing.T) {
	s, _ := meteredServer(t)
	body := scrape(t, s)
	// The series of docs/quality-baseline.md §6 and the job durations of
	// ADR-0005.
	for _, family := range []string{
		"mnemo_http_request_duration_seconds histogram", "mnemo_http_requests_total counter",
		"mnemo_recall_stage_duration_seconds histogram", "mnemo_provider_errors_total counter",
		"mnemo_auth_failures_total counter", "mnemo_jobs_queued gauge", "mnemo_jobs_oldest_age_seconds gauge",
		"mnemo_db_pool_connections_in_use gauge", "mnemo_provider_tokens_total counter",
		"mnemo_job_duration_seconds histogram",
	} {
		wantLines(t, body, "# TYPE "+family)
	}
}

// The durations are powers of two, so their sum is exact.
func TestMetrics_HistogramMatchesHandComputedValues(t *testing.T) {
	s, m := meteredServer(t)
	for _, d := range []time.Duration{3906250 * time.Nanosecond, 15625 * time.Microsecond, 500 * time.Millisecond, 256 * time.Second} {
		m.Stage("recall", "embed", d)
	}
	m.Stage("remember", "embed", time.Second)
	body := scrape(t, s)
	// 1/256 s, 1/64 s, 1/2 s and 256 s against the fixed bounds.
	counts := map[string]int{
		"0.005": 1, "0.01": 1, "0.025": 2, "0.05": 2, "0.1": 2, "0.25": 2, "0.5": 3, "1": 3,
		"2.5": 3, "5": 3, "10": 3, "30": 3, "60": 3, "120": 3, "300": 4, "+Inf": 4,
	}
	for le, n := range counts {
		wantLines(t, body, `mnemo_recall_stage_duration_seconds_bucket{stage="embed",le="`+le+`"} `+strconv.Itoa(n))
	}
	wantLines(t, body,
		`mnemo_recall_stage_duration_seconds_sum{stage="embed"} 256.51953125`,
		`mnemo_recall_stage_duration_seconds_count{stage="embed"} 4`)
	if strings.Count(body, "mnemo_recall_stage_duration_seconds_count") != 1 {
		t.Error("a stage of remember reached the series of recall")
	}
}

func TestMetrics_CountsRequestsByRouteAndCode(t *testing.T) {
	s, _ := meteredServer(t)
	for range 2 {
		s.do(t, "", http.MethodPost, "/v1/recall", recallBody(newSubject(t)))
	}
	wantLines(t, scrape(t, s),
		`mnemo_http_requests_total{route="POST /v1/recall",code="401"} 2`,
		`mnemo_http_request_duration_seconds_count{route="POST /v1/recall",code="401"} 2`)
}

func TestMetrics_RefusedCredentialsAreEvents(t *testing.T) {
	s, _ := meteredServer(t)
	tenant := storetest.Tenant(t)
	readOnly, bound := storetest.Key(t, tenant, "", "read"), storetest.Key(t, tenant, newSubject(t), "read", "write")
	subject := newSubject(t)
	s.do(t, "", http.MethodPost, "/v1/recall", recallBody(subject))
	s.do(t, "mnemo_00000000_unknown", http.MethodPost, "/v1/recall", recallBody(subject))
	s.do(t, readOnly, http.MethodPost, "/v1/episodes", episodesBody(subject))
	s.do(t, bound, http.MethodPost, "/v1/recall", recallBody(subject))

	reasons := []string{"missing", "invalid", "scope", "subject"}
	for _, reason := range reasons {
		wantLines(t, scrape(t, s), `mnemo_auth_failures_total{reason="`+reason+`"} 1`)
	}
	var logged []string
	for line := range strings.Lines(s.log.String()) {
		var rec struct {
			Msg    string  `json:"msg"`
			Reason string  `json:"reason"`
			KeyID  *string `json:"key_id"`
		}
		if json.Unmarshal([]byte(line), &rec) != nil || rec.Msg != "request refused" {
			continue
		}
		logged = append(logged, rec.Reason)
		if authenticated := rec.Reason == "scope" || rec.Reason == "subject"; (rec.KeyID != nil) != authenticated {
			t.Errorf("refusal %q logs key_id %v; want it only for a key that authenticated", rec.Reason, rec.KeyID)
		}
	}
	if strings.Join(logged, " ") != strings.Join(reasons, " ") {
		t.Errorf("refusals logged = %v, want %v", logged, reasons)
	}
}

func TestMetrics_ProviderTokensCounted(t *testing.T) {
	s, _ := meteredServer(t)
	key := storetest.Key(t, storetest.Tenant(t), "", "read", "write")
	subject := newSubject(t)
	wantStatus(t, s.do(t, key, http.MethodPost, "/v1/episodes", episodesBody(subject)), "POST /v1/episodes", http.StatusAccepted, "")
	body := scrape(t, s)
	// "I moved to Medellin" is 19 characters: 5 tokens of the fake embedder.
	wantLines(t, body, `mnemo_provider_tokens_total{provider="fake",model="fake",direction="input"} 5`)
}

// recallResponse posts a recall of subject, which key wrote, and decodes it.
func recallResponse(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	s, _ := meteredServer(t)
	key := storetest.Key(t, storetest.Tenant(t), "", "read", "write")
	subject := newSubject(t)
	wantStatus(t, s.do(t, key, http.MethodPost, "/v1/episodes", episodesBody(subject)), "POST /v1/episodes", http.StatusAccepted, "")
	rec := s.do(t, key, http.MethodPost, "/v1/recall", recallBody(subject))
	wantStatus(t, rec, "POST /v1/recall", http.StatusOK, "")
	var body map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode recall: %v", err)
	}
	return body
}

func TestFR23_RecallResponseHasUsage(t *testing.T) {
	var usage map[string]int
	err := json.Unmarshal(recallResponse(t)["usage"], &usage)
	// "Medellin" is 8 characters: 2 tokens of the fake embedder.
	if n, ok := usage["rerank_tokens"]; err != nil || usage["embedding_tokens"] != 2 || !ok || n != 0 {
		t.Errorf("usage = %v, %v; want embedding_tokens 2 and rerank_tokens 0", usage, err)
	}
}

func TestFR23_RecallResponseHasStageTimings(t *testing.T) {
	var timings map[string]int64
	if err := json.Unmarshal(recallResponse(t)["timings_ms"], &timings); err != nil {
		t.Fatalf("timings_ms: %v", err)
	}
	for _, stage := range []string{"embed", "candidates", "fuse", "rerank", "assemble", "total"} {
		if v, ok := timings[stage]; !ok || v < 0 {
			t.Errorf("timings_ms[%s] = %d, %v; want a duration", stage, v, ok)
		}
	}
}

type usageReport struct {
	GroupBy string `json:"group_by"`
	Groups  []struct {
		Key          string `json:"key"`
		Calls        int    `json:"calls"`
		InputTokens  int    `json:"input_tokens"`
		OutputTokens int    `json:"output_tokens"`
	} `json:"groups"`
}

func getUsage(t *testing.T, s server, key, query string) usageReport {
	t.Helper()
	rec := s.do(t, key, http.MethodGet, "/v1/usage"+query, "")
	wantStatus(t, rec, "GET /v1/usage"+query, http.StatusOK, "")
	var r usageReport
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatalf("decode usage: %v", err)
	}
	return r
}

func TestFR23_UsageReportIsTheTenantsOwn(t *testing.T) {
	s, _ := meteredServer(t)
	keyA := storetest.Key(t, storetest.Tenant(t), "", "read", "write")
	keyB := storetest.Key(t, storetest.Tenant(t), "", "read", "write")
	subject := newSubject(t)
	s.do(t, keyA, http.MethodPost, "/v1/episodes", episodesBody(subject))
	s.do(t, keyA, http.MethodPost, "/v1/recall", recallBody(subject))
	s.do(t, keyB, http.MethodPost, "/v1/recall", recallBody(subject))

	a := getUsage(t, s, keyA, "")
	got := map[string]int{}
	for _, g := range a.Groups {
		got[g.Key] = g.Calls
	}
	if a.GroupBy != "operation" || len(got) != 2 || got["remember"] != 1 || got["recall"] != 1 {
		t.Errorf("usage of A by operation = %+v, want one remember and one recall", a)
	}
	b := getUsage(t, s, keyB, "?group_by=model")
	if len(b.Groups) != 1 || b.Groups[0].Key != "fake" || b.Groups[0].Calls != 1 || b.Groups[0].InputTokens != 2 {
		t.Errorf("usage of B by model = %+v, want its one recall of 2 tokens", b)
	}
}

func TestFR23_UsageReportRejectsInvalidQueries(t *testing.T) {
	s, _ := meteredServer(t)
	key := storetest.Key(t, storetest.Tenant(t), "", "read")
	for _, q := range []string{"?group_by=subject", "?from=yesterday", "?from=2026-03-10T00:00:00Z&to=2026-03-09T00:00:00Z"} {
		wantStatus(t, s.do(t, key, http.MethodGet, "/v1/usage"+q, ""), "GET /v1/usage"+q, http.StatusUnprocessableEntity, "VALIDATION_FAILED")
	}
}

func TestFR10_RerankWithoutRerankerIsDegradedAndCounted(t *testing.T) {
	s, _ := meteredServer(t)
	key := storetest.Key(t, storetest.Tenant(t), "", "read", "write")
	subject := newSubject(t)
	wantStatus(t, s.do(t, key, http.MethodPost, "/v1/episodes", episodesBody(subject)), "POST /v1/episodes", http.StatusAccepted, "")
	rec := s.do(t, key, http.MethodPost, "/v1/recall", `{"subject":"`+subject+`","query":"Medellin","rerank":true}`)
	wantStatus(t, rec, "POST /v1/recall", http.StatusOK, "")
	var got struct {
		Degraded []string `json:"degraded"`
		Episodes []struct {
			Content string `json:"content"`
		} `json:"episodes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Degraded) != 1 || got.Degraded[0] != "rerank" || len(got.Episodes) != 1 {
		t.Errorf("recall %s: want one episode and degraded [rerank]", rec.Body)
	}
	wantLines(t, scrape(t, s), `mnemo_recall_degraded_total{source="rerank"} 1`)
}
