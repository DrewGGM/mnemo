//go:build integration

package mnemo_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DrewGGM/mnemo"
	"github.com/DrewGGM/mnemo/internal/httpapi"
	"github.com/DrewGGM/mnemo/internal/store"
)

// scriptedChat answers with its recorded responses in order and counts the
// calls.
type scriptedChat struct {
	answers []string
	calls   int
}

func (c *scriptedChat) Complete(context.Context, mnemo.ChatRequest) (mnemo.ChatResponse, error) {
	c.calls++
	if c.calls > len(c.answers) {
		return mnemo.ChatResponse{}, errors.New("scriptedChat: no answer left")
	}
	return mnemo.ChatResponse{Text: c.answers[c.calls-1]}, nil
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
	if chat.calls != 1 {
		t.Errorf("model called %d times for one batch, want 1", chat.calls)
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
	chat := &scriptedChat{answers: []string{recordedAnswer(t, answerFact("The user works as a nurse", "", 2))}}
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
	if chat.calls != 2 {
		t.Errorf("model called %d times, want 2", chat.calls)
	}
	if facts := recallFacts(t, s); len(facts) != 1 {
		t.Errorf("recalled %d facts, want the one of the second answer", len(facts))
	}
}

func TestFR3_RememberExtractionFailureKeepsEpisodes(t *testing.T) {
	chat := &scriptedChat{answers: []string{invalidAnswer, invalidAnswer}}
	s := openMemoryWithChat(t, chat).Scope(devTenant, newSubject(t))
	res, err := rememberSession(t, s)
	if !errors.Is(err, mnemo.ErrExtraction) {
		t.Errorf("Remember = %v, want ErrExtraction", err)
	}
	if len(res.EpisodeIDs) != 2 {
		t.Errorf("Remember returned %d episode ids, want the 2 stored", len(res.EpisodeIDs))
	}
	if got := recall(t, s, "Medellin"); len(got) != 2 {
		t.Errorf("recalled %d episodes after the failed extraction, want 2", len(got))
	}
	if facts := recallFacts(t, s); len(facts) != 0 {
		t.Errorf("recalled %d facts, want 0", len(facts))
	}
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

func TestFR3_RememberWithoutWaitDoesNotExtract(t *testing.T) {
	chat := &scriptedChat{}
	s := openMemoryWithChat(t, chat).Scope(devTenant, newSubject(t))
	remember(t, s, "s-1", "I moved to Medellin")
	if chat.calls != 0 {
		t.Errorf("model called %d times without WaitForExtraction, want 0", chat.calls)
	}
}

func TestFacts_RecallRejectsUnsupportedSources(t *testing.T) {
	s := openMemory(t).Scope(devTenant, newSubject(t))
	for name, opt := range map[string]mnemo.RecallOption{
		"empty":         mnemo.Sources(),
		"not available": mnemo.Sources(mnemo.SourceFactsVector, "facts.fts"),
	} {
		if _, err := s.Recall(t.Context(), "Medellin", opt); !errors.Is(err, mnemo.ErrInvalidInput) {
			t.Errorf("%s: Recall = %v, want ErrInvalidInput", name, err)
		}
	}
}

// recallResponse is what a test checks of the JSON of POST /v1/recall.
type recallResponse struct {
	Facts []struct {
		Statement string            `json:"statement"`
		ValidFrom string            `json:"valid_from"`
		Status    string            `json:"status"`
		Sources   []json.RawMessage `json:"sources"`
	} `json:"facts"`
	Episodes []json.RawMessage `json:"episodes"`
}

func postRecall(t *testing.T, mem *mnemo.Memory, body string) recallResponse {
	t.Helper()
	rec := httptest.NewRecorder()
	httpapi.NewServer(httpapi.Deps{Memory: mem}).ServeHTTP(rec, jsonRequest(t, "/v1/recall", body))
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
func postEpisodes(t *testing.T, mem *mnemo.Memory, subject, path string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"subject":"` + subject + `","session_id":"s-1","messages":[` +
		`{"role":"user","content":"I moved to Medellin","occurred_at":"2026-08-02T09:30:00Z"},` +
		`{"role":"user","content":"I started working as a nurse","occurred_at":"2026-08-02T09:31:00Z"}]}`
	rec := httptest.NewRecorder()
	httpapi.NewServer(httpapi.Deps{Memory: mem}).ServeHTTP(rec, jsonRequest(t, path, body))
	return rec
}

// jsonRequest is a JSON POST to path from loopback, as /v1 requires, with a
// read and write key of devTenant.
func jsonRequest(t *testing.T, path, body string) *http.Request {
	t.Helper()
	key, err := store.CreateKey(t.Context(), testURL("MNEMO_TEST_ADMIN_DATABASE_URL", "mnemo_admin"), devTenant, []string{"read", "write"}, nil)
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
	if chat.calls != 1 {
		t.Errorf("extractor calls = %d, want 1", chat.calls)
	}
	if facts := recallFacts(t, mem.Scope(devTenant, subject)); len(facts) != 1 {
		t.Errorf("recall returned %d facts, want 1", len(facts))
	}
}

func TestFR3_PostEpisodesWithoutWaitDoesNotExtract(t *testing.T) {
	chat := &scriptedChat{}
	mem := openMemoryWithChat(t, chat)
	if status := postEpisodes(t, mem, newSubject(t), "/v1/episodes").Code; status != http.StatusAccepted {
		t.Fatalf("POST /v1/episodes status = %d, want 202", status)
	}
	if chat.calls != 0 {
		t.Errorf("extractor calls = %d, want 0", chat.calls)
	}
}

func TestFR3_PostEpisodesWithWaitAnswers202WhenExtractionFails(t *testing.T) {
	chat := &scriptedChat{}
	mem := openMemoryWithChat(t, chat)
	rec := postEpisodes(t, mem, newSubject(t), "/v1/episodes?wait=true")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /v1/episodes?wait=true with a failing extractor: status = %d, want 202", rec.Code)
	}
	var got struct {
		EpisodeIDs []string `json:"episode_ids"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.EpisodeIDs) != 2 {
		t.Errorf("body = %s, want the 2 stored episode_ids", rec.Body.Bytes())
	}
	if chat.calls != 1 {
		t.Errorf("extractor calls = %d, want 1", chat.calls)
	}
}
