//go:build integration

package mnemo_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo"
	"github.com/DrewGGM/mnemo/internal/httpapi"
	"github.com/DrewGGM/mnemo/internal/store"
	"github.com/DrewGGM/mnemo/internal/store/storetest"
)

// scriptedChat answers with its recorded responses in order and counts the
// calls, which the worker makes from its own goroutine.
type scriptedChat struct {
	answers []string
	mu      sync.Mutex
	n       int
}

func (c *scriptedChat) Complete(context.Context, mnemo.ChatRequest) (mnemo.ChatResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
	if c.n > len(c.answers) {
		return mnemo.ChatResponse{}, errors.New("scriptedChat: no answer left")
	}
	return mnemo.ChatResponse{Text: c.answers[c.n-1]}, nil
}

func (c *scriptedChat) calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

const invalidAnswer = `{"facts": [`

// answerFact is one item of a recorded answer; validFrom "" leaves the date
// to the source episode.
func answerFact(statement, validFrom string, seqs ...int) map[string]any {
	return map[string]any{
		"subject": "user", "predicate": "lives_in", "object": "Medellin", "object_is_entity": true,
		"statement": statement, "valid_from": validFrom, "valid_to": "", "confidence": 0.9, "source_seq": seqs,
	}
}

func recordedAnswer(t *testing.T, facts ...map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"facts": facts})
	if err != nil {
		t.Fatalf("marshal answer: %v", err)
	}
	return string(b)
}

var (
	firstAt  = time.Date(2026, 8, 2, 9, 30, 0, 0, time.UTC)
	secondAt = time.Date(2026, 8, 2, 9, 31, 0, 0, time.UTC)
)

// rememberSession stores two user messages in session s-1, seq 1 and 2,
// waiting for their extraction.
func rememberSession(t *testing.T, s *mnemo.Scope) (mnemo.RememberResult, error) {
	t.Helper()
	return s.Remember(t.Context(), []mnemo.Message{
		{Role: "user", Content: "I moved to Medellin", OccurredAt: firstAt},
		{Role: "user", Content: "I started working as a nurse", OccurredAt: secondAt},
	}, mnemo.WithSession("s-1"), mnemo.WaitForExtraction(time.Minute))
}

func recallFacts(t *testing.T, s *mnemo.Scope) []mnemo.Fact {
	t.Helper()
	res, err := s.Recall(t.Context(), "Medellin", mnemo.Sources(mnemo.SourceFactsVector))
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if len(res.Episodes) != 0 {
		t.Errorf("recall with facts.vector only returned %d episodes, want 0", len(res.Episodes))
	}
	return res.Facts
}

// describe writes what a test checks of a fact, with times in RFC 3339.
func describe(f mnemo.Fact) string {
	validFrom := "<nil>"
	if f.ValidFrom != nil {
		validFrom = f.ValidFrom.Format(time.RFC3339)
	}
	out := fmt.Sprintf("%s | %s | %s | valid from %s", f.Statement, f.Status, f.Trust, validFrom)
	for _, src := range f.Sources {
		episode := "<nil>"
		if src.EpisodeID != nil {
			episode = fmt.Sprintf("%x", *src.EpisodeID)
		}
		out += fmt.Sprintf(" | source %s %s#%d %s %s", episode, src.SessionID, src.Seq, src.OccurredAt.Format(time.RFC3339), src.Role)
	}
	return out
}

func TestFR3_RememberStoresExtractedFactsWithSources(t *testing.T) {
	chat := &scriptedChat{answers: []string{recordedAnswer(t,
		answerFact("The user lives in Medellin", "2026-08-01", 1),
		answerFact("The user lives somewhere", "", 9),
	)}}
	s := openMemoryWithChat(t, chat).Scope(devTenant, newSubject(t))
	res, err := rememberSession(t, s)
	if err != nil {
		t.Fatalf("Remember: %v", err)
	}
	if chat.calls() != 1 {
		t.Errorf("model called %d times for one batch, want 1", chat.calls())
	}
	// The candidate with an unknown seq is dropped.
	facts := recallFacts(t, s)
	want := fmt.Sprintf("The user lives in Medellin | active | user | valid from 2026-08-01T00:00:00Z"+
		" | source %x s-1#1 2026-08-02T09:30:00Z user", res.EpisodeIDs[0])
	if len(facts) != 1 || describe(facts[0]) != want {
		t.Errorf("facts = %+v, want one: %s", facts, want)
	}
}

func TestFR4_RememberDefaultsValidFromToSourceEpisode(t *testing.T) {
	chat := &scriptedChat{answers: []string{recordedAnswer(t, answerFact("The user works as a nurse in Medellin", "", 2))}}
	s := openMemoryWithChat(t, chat).Scope(devTenant, newSubject(t))
	if _, err := rememberSession(t, s); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	facts := recallFacts(t, s)
	if len(facts) != 1 || facts[0].ValidFrom == nil || !facts[0].ValidFrom.Equal(secondAt) {
		t.Errorf("facts = %+v, want one valid from the occurred_at of seq 2", facts)
	}
}

func TestFR3_RememberRetriesInvalidAnswer(t *testing.T) {
	chat := &scriptedChat{answers: []string{invalidAnswer, recordedAnswer(t, answerFact("The user lives in Medellin", "", 1))}}
	s := openMemoryWithChat(t, chat).Scope(devTenant, newSubject(t))
	if _, err := rememberSession(t, s); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	if chat.calls() != 2 {
		t.Errorf("model called %d times, want 2", chat.calls())
	}
	if facts := recallFacts(t, s); len(facts) != 1 {
		t.Errorf("recalled %d facts, want the one of the second answer", len(facts))
	}
}

func TestFR3_RememberExtractionFailureKeepsEpisodes(t *testing.T) {
	chat := &scriptedChat{answers: []string{invalidAnswer, invalidAnswer}}
	mem := openMemoryWithChat(t, chat)
	s := mem.Scope(devTenant, newSubject(t))
	// The wait ends before the retry of the failed attempt, 2 s after it.
	res, err := s.Remember(t.Context(), messages("I moved to Medellin", "I work as a nurse"),
		mnemo.WithSession("s-1"), mnemo.WaitForExtraction(1500*time.Millisecond))
	if err != nil || res.ExtractionDone || len(res.EpisodeIDs) != 2 || res.JobID == nil {
		t.Fatalf("Remember = %+v, %v; want the 2 episodes, the job and the extraction not done", res, err)
	}
	if got := recall(t, s, "Medellin"); len(got) != 2 {
		t.Errorf("recalled %d episodes after the failed attempt, want 2", len(got))
	}
	if facts := recallFacts(t, s); len(facts) != 0 {
		t.Errorf("recalled %d facts, want 0", len(facts))
	}
	job, err := mem.Job(t.Context(), mnemo.Principal{TenantID: devTenant}, *res.JobID)
	if err != nil || job.Status != "queued" || job.Attempts != 1 || job.Error != "the extraction failed" {
		t.Errorf("job = %+v, %v; want queued for a retry after 1 attempt, with the stage that failed", job, err)
	}
}

// A job that failed for good makes the write that waits for it return
// ErrExtraction, also when the write repeats one with its idempotency key.
func TestFR3_RememberReportsAFailedExtractionJob(t *testing.T) {
	mem := openQueue(t, &scriptedChat{})
	s := mem.Scope(devTenant, newSubject(t))
	msgs := messages("I moved to Medellin")
	first, err := s.Remember(t.Context(), msgs, mnemo.WithIdempotencyKey("k-1"))
	if err != nil || first.JobID == nil {
		t.Fatalf("Remember = %+v, %v; want a queued job", first, err)
	}
	storetest.AsAdminIn(t, mem.adminURL, "UPDATE jobs SET status = 'failed', attempts = 5, error = 'the extraction failed' WHERE id = $1", *first.JobID)
	again, err := s.Remember(t.Context(), msgs, mnemo.WithIdempotencyKey("k-1"), mnemo.WaitForExtraction(time.Minute))
	if !errors.Is(err, mnemo.ErrExtraction) || again.ExtractionDone || !slices.Equal(again.EpisodeIDs, first.EpisodeIDs) {
		t.Errorf("repeated Remember = %+v, %v; want the first's episodes and ErrExtraction", again, err)
	}
}

// When the embedder fails, the write stores its episodes without
// embeddings and queues their embedding (TestJobs_EmbedFillsMissingVectors
// runs that job).
func TestFR1_EmbedderFailureStoresEpisodesWithoutVectors(t *testing.T) {
	appURL, adminURL := storetest.IsolatedDB(t)
	pool, err := pgxpool.New(t.Context(), appURL)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	mem, err := mnemo.Open(t.Context(), pool, mnemo.Config{Embedder: failingEmbedder{}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	subject := newSubject(t)
	res, err := mem.Scope(devTenant, subject).Remember(t.Context(), messages("I moved to Medellin", "I work as a nurse"), mnemo.WithSession("s-1"))
	if err != nil || len(res.EpisodeIDs) != 2 {
		t.Fatalf("Remember with a failing embedder = %+v, %v; want the 2 episodes stored", res, err)
	}
	if n := countAsAdmin(t, adminURL, "SELECT count(*) FROM episodes WHERE subject_id = $1 AND embedding IS NULL", subject); n != 2 {
		t.Errorf("%d episodes without embedding, want 2", n)
	}
	if n := countAsAdmin(t, adminURL, "SELECT count(*) FROM jobs WHERE subject_id = $1 AND kind = 'embed' AND status = 'queued'", subject); n != 1 {
		t.Errorf("%d queued embed jobs, want 1", n)
	}
}

// failingEmbedder fails every call.
type failingEmbedder struct{}

func (failingEmbedder) Embed(context.Context, []string) ([][]float32, mnemo.Usage, error) {
	return nil, mnemo.Usage{}, errors.New("embedder down")
}

func (failingEmbedder) Dim() int { return 1024 }

func countAsAdmin(t *testing.T, adminURL, sql string, args ...any) int {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), adminURL)
	if err != nil {
		t.Fatalf("connect as mnemo_admin: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	var n int
	if err := conn.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

func TestFR3_FactTrustIsTheLeastTrustedSource(t *testing.T) {
	for _, tc := range []struct{ role, want string }{{"user", "user"}, {"assistant", "assistant"}, {"tool", "untrusted"}} {
		chat := &scriptedChat{answers: []string{recordedAnswer(t, answerFact("The user lives in Medellin", "", 1, 2))}}
		s := openMemoryWithChat(t, chat).Scope(devTenant, newSubject(t))
		_, err := s.Remember(t.Context(), []mnemo.Message{
			{Role: "user", Content: "I moved to Medellin", OccurredAt: firstAt},
			{Role: tc.role, Content: "Medellin it is", OccurredAt: secondAt},
		}, mnemo.WaitForExtraction(time.Minute))
		if err != nil {
			t.Fatalf("Remember: %v", err)
		}
		if facts := recallFacts(t, s); len(facts) != 1 || facts[0].Trust != tc.want {
			t.Errorf("with a %s source: facts = %+v, want one with trust %s", tc.role, facts, tc.want)
		}
	}
}

func TestFR1_RememberWithoutWaitReturnsBeforeExtraction(t *testing.T) {
	mem := openQueue(t, &scriptedChat{})
	res, err := mem.Scope(devTenant, newSubject(t)).Remember(t.Context(), messages("I moved to Medellin"))
	if err != nil || res.JobID == nil || res.ExtractionDone {
		t.Fatalf("Remember = %+v, %v; want the episode and its extraction job, not done", res, err)
	}
	job, err := mem.Job(t.Context(), mnemo.Principal{TenantID: devTenant}, *res.JobID)
	if err != nil || job.Kind != "extract" || job.Status != "queued" || job.Attempts != 0 {
		t.Errorf("job = %+v, %v; want a queued extract job", job, err)
	}
}

func TestFacts_RecallRejectsUnsupportedSources(t *testing.T) {
	s := openMemory(t).Scope(devTenant, newSubject(t))
	for name, opt := range map[string]mnemo.RecallOption{
		"empty":         mnemo.Sources(),
		"not available": mnemo.Sources(mnemo.SourceFactsVector, "facts.bm25"),
		"repeated":      mnemo.Sources(mnemo.SourceFactsFTS, mnemo.SourceEpisodesFTS, mnemo.SourceFactsFTS),
	} {
		if _, err := s.Recall(t.Context(), "Medellin", opt); !errors.Is(err, mnemo.ErrInvalidInput) {
			t.Errorf("%s: Recall = %v, want ErrInvalidInput", name, err)
		}
	}
}

// recallResponse is what a test checks of the JSON of POST /v1/recall.
type recallResponse struct {
	Facts    []recalledFact    `json:"facts"`
	Episodes []json.RawMessage `json:"episodes"`
}

type recalledFact struct {
	Statement string            `json:"statement"`
	ValidFrom string            `json:"valid_from"`
	Status    string            `json:"status"`
	Sources   []json.RawMessage `json:"sources"`
}

func postRecall(t *testing.T, mem extracting, body string) recallResponse {
	t.Helper()
	rec := httptest.NewRecorder()
	httpapi.NewServer(httpapi.Deps{Memory: mem.Memory}).ServeHTTP(rec, jsonRequest(t, mem.adminURL, "/v1/recall", body))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}
	var got recallResponse
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return got
}

func TestFacts_RecallOverHTTPReturnsFacts(t *testing.T) {
	chat := &scriptedChat{answers: []string{recordedAnswer(t, answerFact("The user lives in Medellin", "", 1))}}
	mem := openMemoryWithChat(t, chat)
	subject := newSubject(t)
	res, err := rememberSession(t, mem.Scope(devTenant, subject))
	if err != nil {
		t.Fatalf("Remember: %v", err)
	}
	got := postRecall(t, mem, `{"subject":"`+subject+`","query":"Medellin","sources":["facts.vector"]}`)
	if len(got.Facts) != 1 || len(got.Episodes) != 0 {
		t.Fatalf("response has %d facts and %d episodes, want 1 and 0", len(got.Facts), len(got.Episodes))
	}
	f := got.Facts[0]
	if f.Statement != "The user lives in Medellin" || f.ValidFrom != "2026-08-02T09:30:00Z" || f.Status != "active" {
		t.Errorf("fact = %+v, want the statement, valid_from of seq 1 and status active", f)
	}
	id := res.EpisodeIDs[0]
	want := fmt.Sprintf(`{"episode_id":"%x-%x-%x-%x-%x","session_id":"s-1","seq":1,"occurred_at":"2026-08-02T09:30:00Z","role":"user"}`,
		id[0:4], id[4:6], id[6:8], id[8:10], id[10:16])
	if len(f.Sources) != 1 || string(f.Sources[0]) != want {
		t.Errorf("sources = %s, want [%s]", f.Sources, want)
	}
}

// postEpisodes stores two user messages of session s-1 over HTTP at path and
// returns the response.
func postEpisodes(t *testing.T, mem extracting, subject, path string, header ...string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"subject":"` + subject + `","session_id":"s-1","messages":[` +
		`{"role":"user","content":"I moved to Medellin","occurred_at":"2026-08-02T09:30:00Z"},` +
		`{"role":"user","content":"I started working as a nurse","occurred_at":"2026-08-02T09:31:00Z"}]}`
	rec := httptest.NewRecorder()
	req := jsonRequest(t, mem.adminURL, path, body)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	httpapi.NewServer(httpapi.Deps{Memory: mem.Memory}).ServeHTTP(rec, req)
	return rec
}

// jsonRequest is a JSON POST to path with a read and write key of
// devTenant in the database of adminURL.
func jsonRequest(t *testing.T, adminURL, path, body string) *http.Request {
	t.Helper()
	key, err := store.CreateKey(t.Context(), adminURL, devTenant, []string{"read", "write"}, nil)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:8080"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	return req
}

func TestFR3_PostEpisodesWithWaitExtracts(t *testing.T) {
	chat := &scriptedChat{answers: []string{recordedAnswer(t, answerFact("The user lives in Medellin", "", 1))}}
	mem := openMemoryWithChat(t, chat)
	subject := newSubject(t)
	if status := postEpisodes(t, mem, subject, "/v1/episodes?wait=true").Code; status != http.StatusOK {
		t.Fatalf("POST /v1/episodes?wait=true status = %d, want 200", status)
	}
	if chat.calls() != 1 {
		t.Errorf("extractor calls = %d, want 1", chat.calls())
	}
	if facts := recallFacts(t, mem.Scope(devTenant, subject)); len(facts) != 1 {
		t.Errorf("recall returned %d facts, want 1", len(facts))
	}
}

func TestFR1_PostEpisodesWithoutWaitAnswersBeforeExtraction(t *testing.T) {
	mem := openQueue(t, &scriptedChat{})
	rec := postEpisodes(t, mem, newSubject(t), "/v1/episodes")
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"job_id":"`) {
		t.Fatalf("POST /v1/episodes = %d %s, want 202 with the job_id", rec.Code, rec.Body)
	}
}

func TestFR3_PostEpisodesWithWaitAnswers202WhenExtractionFails(t *testing.T) {
	mem := openQueue(t, &scriptedChat{})
	subject := newSubject(t)
	first := postEpisodes(t, mem, subject, "/v1/episodes", "Idempotency-Key", "k-1")
	var got struct {
		EpisodeIDs []string `json:"episode_ids"`
		JobID      string   `json:"job_id"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &got); err != nil || len(got.EpisodeIDs) != 2 || got.JobID == "" {
		t.Fatalf("body = %s, want the 2 stored episode_ids and the job_id", first.Body.Bytes())
	}
	storetest.AsAdminIn(t, mem.adminURL, "UPDATE jobs SET status = 'failed', attempts = 5, error = 'the extraction failed' WHERE id = $1::uuid", got.JobID)
	rec := postEpisodes(t, mem, subject, "/v1/episodes?wait=true", "Idempotency-Key", "k-1")
	if rec.Code != http.StatusAccepted || rec.Body.String() != first.Body.String() {
		t.Errorf("POST /v1/episodes?wait=true after the job failed = %d %s, want 202 with the original body %s", rec.Code, rec.Body, first.Body)
	}
}
