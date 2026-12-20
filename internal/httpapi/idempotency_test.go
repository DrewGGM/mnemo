//go:build integration

package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/DrewGGM/mnemo"
	"github.com/DrewGGM/mnemo/internal/store/storetest"
)

// write posts body to /v1/episodes, with the query in query if any, with
// key and, unless it is "", the Idempotency-Key header idem.
func (s server) write(t *testing.T, key, idem, body string, query ...string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/episodes"+strings.Join(query, ""), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	if idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}
	s.handler.ServeHTTP(rec, req)
	return rec
}

// episodeCount is how many episodes of subject recall finds; every test
// here stores fewer than the 40 it returns at most.
func (s server) episodeCount(t *testing.T, key, subject string) int {
	t.Helper()
	rec := s.do(t, key, http.MethodPost, "/v1/recall", `{"subject":"`+subject+`","query":"Medellin","max_tokens":16000}`)
	var got struct {
		Episodes []json.RawMessage `json:"episodes"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("recall: %v (status %d)", err, rec.Code)
	}
	return len(got.Episodes)
}

func twoMessages(subject, second string) string {
	return `{"subject":"` + subject + `","session_id":"s-1","messages":[
		{"role":"user","content":"I moved to Medellin","occurred_at":"2026-03-10T15:04:00Z"},
		{"role":"assistant","content":"` + second + `","occurred_at":"2026-03-10T15:04:05Z"}]}`
}

func withSeqs(subject, content string) string {
	return `{"subject":"` + subject + `","session_id":"s-1","messages":[
		{"seq":1,"role":"user","content":"I moved to Medellin","occurred_at":"2026-03-10T15:04:00Z"},
		{"seq":2,"role":"user","content":"` + content + `","occurred_at":"2026-03-10T15:05:00Z"}]}`
}

func TestFR2_ReplayReturnsTheOriginalResponse(t *testing.T) {
	s := newServer(t, nil)
	key := storetest.Key(t, storetest.Tenant(t), "", "read", "write")
	subject := newSubject(t)
	first := s.write(t, key, "k-1", twoMessages(subject, "Noted"))
	wantStatus(t, first, "first write", http.StatusAccepted, "")
	// The same body with its keys in another order and a time in another zone.
	reordered := `{"messages":[{"occurred_at":"2026-03-10T10:04:00-05:00","content":"I moved to Medellin","role":"user"},
		{"content":"Noted","role":"assistant","occurred_at":"2026-03-10T15:04:05Z"}],"session_id":"s-1","subject":"` + subject + `"}`
	again := s.write(t, key, "k-1", reordered)
	if again.Code != first.Code || again.Body.String() != first.Body.String() {
		t.Errorf("replay = %d %s, want the original %d %s", again.Code, again.Body, first.Code, first.Body)
	}
	if n := s.episodeCount(t, key, subject); n != 2 {
		t.Errorf("%d episodes after the replay, want 2", n)
	}
}

func TestFR2_SameKeyWithAnotherBodyReturns409(t *testing.T) {
	s := newServer(t, nil)
	key := storetest.Key(t, storetest.Tenant(t), "", "read", "write")
	subject := newSubject(t)
	wantStatus(t, s.write(t, key, "k-1", twoMessages(subject, "Noted")), "first write", http.StatusAccepted, "")
	wantStatus(t, s.write(t, key, "k-1", twoMessages(subject, "Got it")), "same key, another body", http.StatusConflict, "IDEMPOTENCY_CONFLICT")
	if n := s.episodeCount(t, key, subject); n != 2 {
		t.Errorf("%d episodes after the conflict, want 2", n)
	}
}

func TestFR2_KeyScopedBySubject(t *testing.T) {
	s := newServer(t, nil)
	key := storetest.Key(t, storetest.Tenant(t), "", "read", "write")
	a, b := newSubject(t), newSubject(t)
	recA := s.write(t, key, "shared", twoMessages(a, "Noted"))
	recB := s.write(t, key, "shared", twoMessages(b, "Got it"))
	wantStatus(t, recA, "subject A", http.StatusAccepted, "")
	wantStatus(t, recB, "subject B with the same key and another body", http.StatusAccepted, "")
	if recA.Body.String() == recB.Body.String() {
		t.Error("subject B got the response of subject A's write")
	}
	if na, nb := s.episodeCount(t, key, a), s.episodeCount(t, key, b); na != 2 || nb != 2 {
		t.Errorf("episodes of A and B = %d and %d, want 2 each", na, nb)
	}
}

func TestFR2_SameSeqAndContentReturnsTheStoredEpisodes(t *testing.T) {
	s := newServer(t, nil)
	key := storetest.Key(t, storetest.Tenant(t), "", "read", "write")
	subject := newSubject(t)
	first := s.write(t, key, "", withSeqs(subject, "It is warm"))
	wantStatus(t, first, "first write", http.StatusAccepted, "")
	again := s.write(t, key, "", withSeqs(subject, "It is warm"))
	if again.Code != first.Code || again.Body.String() != first.Body.String() {
		t.Errorf("resend = %d %s, want %d %s", again.Code, again.Body, first.Code, first.Body)
	}
	if n := s.episodeCount(t, key, subject); n != 2 {
		t.Errorf("%d episodes after the resend, want 2", n)
	}
}

func TestFR2_SameSeqWithAnotherContentReturns409(t *testing.T) {
	s := newServer(t, nil)
	key := storetest.Key(t, storetest.Tenant(t), "", "read", "write")
	subject := newSubject(t)
	wantStatus(t, s.write(t, key, "", withSeqs(subject, "It is warm")), "first write", http.StatusAccepted, "")
	wantStatus(t, s.write(t, key, "", withSeqs(subject, "It is cold")), "same seq, another content", http.StatusConflict, "EPISODE_CONFLICT")
}

func TestFR2_SeqThatLeavesAGapReturns422(t *testing.T) {
	s := newServer(t, nil)
	key := storetest.Key(t, storetest.Tenant(t), "", "read", "write")
	body := `{"subject":"` + newSubject(t) + `","session_id":"s-1","messages":[{"seq":3,"role":"user","content":"x"}]}`
	wantStatus(t, s.write(t, key, "", body), "seq 3 in an empty session", http.StatusUnprocessableEntity, "VALIDATION_FAILED")
}

func TestFR2_ConcurrentRequestsWithOneKeyStoreOnce(t *testing.T) {
	s := newServer(t, nil)
	key := storetest.Key(t, storetest.Tenant(t), "", "read", "write")
	subject := newSubject(t)
	var wg sync.WaitGroup
	recs := make([]*httptest.ResponseRecorder, 2)
	for i := range recs {
		wg.Go(func() { recs[i] = s.write(t, key, "k-1", twoMessages(subject, "Noted")) })
	}
	wg.Wait()
	for i, rec := range recs {
		wantStatus(t, rec, "concurrent write", http.StatusAccepted, "")
		if rec.Body.String() != recs[0].Body.String() {
			t.Errorf("response %d = %s, want %s", i, rec.Body, recs[0].Body)
		}
	}
	if n := s.episodeCount(t, key, subject); n != 2 {
		t.Errorf("%d episodes after two concurrent writes with one key, want 2", n)
	}
}

func TestFR2_PartialResendStoresOnlyTheRest(t *testing.T) {
	s := newServer(t, nil)
	key := storetest.Key(t, storetest.Tenant(t), "", "read", "write")
	subject := newSubject(t)
	first := s.write(t, key, "", withSeqs(subject, "It is warm"))
	wantStatus(t, first, "first write", http.StatusAccepted, "")
	three := strings.Replace(withSeqs(subject, "It is warm"), `]}`,
		`,{"seq":3,"role":"user","content":"And sunny","occurred_at":"2026-03-10T15:06:00Z"}]}`, 1)
	again := s.write(t, key, "", three)
	wantStatus(t, again, "seqs 1 to 3 after 1 and 2", http.StatusAccepted, "")
	before, after := episodeIDs(t, first), episodeIDs(t, again)
	if len(after) != 3 || after[0] != before[0] || after[1] != before[1] {
		t.Errorf("episode_ids = %v after %v, want the first two kept and one more", after, before)
	}
	if n := s.episodeCount(t, key, subject); n != 3 {
		t.Errorf("%d episodes, want 3", n)
	}
}

func TestFR2_KeyReusedAfter24Hours(t *testing.T) {
	s := newServer(t, nil)
	key := storetest.Key(t, storetest.Tenant(t), "", "read", "write")
	subject := newSubject(t)
	wantStatus(t, s.write(t, key, "k-1", twoMessages(subject, "Noted")), "first write", http.StatusAccepted, "")
	storetest.AsAdmin(t, "UPDATE idempotency_keys SET created_at = now() - interval '25 hours' WHERE subject_id = $1", subject)
	wantStatus(t, s.write(t, key, "k-1", twoMessages(subject, "Got it")), "the key 25 h later, another body", http.StatusAccepted, "")
	if n := s.episodeCount(t, key, subject); n != 4 {
		t.Errorf("%d episodes after reusing an expired key, want 4", n)
	}
}

func TestFR2_IdempotencyKeyOver256BytesReturns422(t *testing.T) {
	s := newServer(t, nil)
	key := storetest.Key(t, storetest.Tenant(t), "", "read", "write")
	rec := s.write(t, key, strings.Repeat("k", 257), twoMessages(newSubject(t), "Noted"))
	wantStatus(t, rec, "a 257-byte key", http.StatusUnprocessableEntity, "VALIDATION_FAILED")
}

// countingChat extracts oneFact from every batch and counts its calls.
type countingChat struct{ calls atomic.Int32 }

func (c *countingChat) Complete(context.Context, mnemo.ChatRequest) (mnemo.ChatResponse, error) {
	c.calls.Add(1)
	return mnemo.ChatResponse{Text: oneFact}, nil
}

// A replay with ?wait=true stores and queues nothing: it waits for the job
// of the first request, and answers 200 with the original body once that
// job is done.
func TestFR2_ReplayDoesNotExtractAgain(t *testing.T) {
	chat := &countingChat{}
	s := newServer(t, chat)
	key := s.key(t, s.tenant(t), "", "read", "write")
	subject := newSubject(t)
	first := s.write(t, key, "k-1", twoMessages(subject, "Noted"), "?wait=true")
	wantStatus(t, first, "first write with wait", http.StatusOK, "")
	again := s.write(t, key, "k-1", twoMessages(subject, "Noted"), "?wait=true")
	wantStatus(t, again, "replay with wait", http.StatusOK, "")
	if again.Body.String() != first.Body.String() {
		t.Errorf("replay body = %s, want %s", again.Body, first.Body)
	}
	if n := chat.calls.Load(); n != 1 {
		t.Errorf("the extractor was called %d times, want 1", n)
	}
}

func episodeIDs(t *testing.T, rec *httptest.ResponseRecorder) []string {
	t.Helper()
	var got struct {
		EpisodeIDs []string `json:"episode_ids"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("episode_ids: %v (%s)", err, rec.Body)
	}
	return got.EpisodeIDs
}
