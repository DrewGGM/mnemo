//go:build integration

package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DrewGGM/mnemo"
	"github.com/DrewGGM/mnemo/internal/httpapi"
)

// blockingChat answers only when the test ends.
type blockingChat struct{ calls atomic.Int32 }

func (c *blockingChat) Complete(ctx context.Context, _ mnemo.ChatRequest) (mnemo.ChatResponse, error) {
	c.calls.Add(1)
	<-ctx.Done()
	return mnemo.ChatResponse{}, ctx.Err()
}

type jobResponse struct {
	ID         string          `json:"id"`
	Kind       string          `json:"kind"`
	Status     string          `json:"status"`
	Attempts   int             `json:"attempts"`
	Error      *string         `json:"error"`
	Result     json.RawMessage `json:"result"`
	FinishedAt *time.Time      `json:"finished_at"`
}

// written decodes the response of POST /v1/episodes.
func written(t *testing.T, body []byte) (ids []string, jobID string) {
	t.Helper()
	var got struct {
		EpisodeIDs []string `json:"episode_ids"`
		JobID      string   `json:"job_id"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode the write: %v (%s)", err, body)
	}
	return got.EpisodeIDs, got.JobID
}

func (s server) job(t *testing.T, key, id string) jobResponse {
	t.Helper()
	rec := s.do(t, key, http.MethodGet, "/v1/jobs/"+id, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/jobs/%s: status = %d, want 200 (%s)", id, rec.Code, rec.Body)
	}
	var j jobResponse
	if err := json.NewDecoder(rec.Body).Decode(&j); err != nil {
		t.Fatalf("decode the job: %v", err)
	}
	return j
}

func TestFR1_WriteAnswersBeforeExtraction(t *testing.T) {
	chat := &blockingChat{}
	s := newServer(t, chat)
	key := s.key(t, s.tenant(t), "", "read", "write")
	subject := newSubject(t)
	rec := s.do(t, key, http.MethodPost, "/v1/episodes", twoMessages(subject, "Noted"))
	wantStatus(t, rec, "POST /v1/episodes while the extractor hangs", http.StatusAccepted, "")
	ids, jobID := written(t, rec.Body.Bytes())
	if len(ids) != 2 || jobID == "" {
		t.Fatalf("body = %s, want 2 episode_ids and a job_id", rec.Body)
	}
	if j := s.job(t, key, jobID); j.ID != jobID || j.Kind != "extract" || (j.Status != "queued" && j.Status != "running") {
		t.Errorf("job = %+v, want the extract job, queued or running", j)
	}
	// The episodes are recallable before their facts exist.
	if n := s.episodeCount(t, key, subject); n != 2 {
		t.Errorf("recall found %d episodes during the extraction, want 2", n)
	}
}

func TestFR1_WaitAnswers200WhenTheJobIsDone(t *testing.T) {
	s := newServer(t, chatWithAnswer(oneFact))
	key := s.key(t, s.tenant(t), "", "read", "write")
	rec := s.do(t, key, http.MethodPost, "/v1/episodes?wait=true", episodesBody(newSubject(t)))
	wantStatus(t, rec, "POST /v1/episodes?wait=true", http.StatusOK, "")
	_, jobID := written(t, rec.Body.Bytes())
	j := s.job(t, key, jobID)
	if j.Status != "done" || j.Attempts != 1 || string(j.Result) != `{"facts":1}` || j.Error != nil || j.FinishedAt == nil {
		t.Errorf("job = %+v, result %s; want done after 1 attempt with one fact", j, j.Result)
	}
}

func TestFR1_WaitAnswers202WhenTheWaitEnds(t *testing.T) {
	chat := &blockingChat{}
	s := serverWith(t, mnemo.Config{Chat: chat, Embedder: mnemo.FakeEmbedder(1024)},
		func(d httpapi.Deps) httpapi.Deps { return httpapi.WithExtractionWait(d, 100*time.Millisecond) })
	key := s.key(t, s.tenant(t), "", "read", "write")
	rec := s.do(t, key, http.MethodPost, "/v1/episodes?wait=true", episodesBody(newSubject(t)))
	wantStatus(t, rec, "POST /v1/episodes?wait=true past the wait", http.StatusAccepted, "")
	if _, jobID := written(t, rec.Body.Bytes()); jobID == "" {
		t.Errorf("body = %s, want the job_id to ask for later", rec.Body)
	}
}

func TestFR1_JobOutOfReachIsNotFound(t *testing.T) {
	s := newServer(t, chatWithAnswer(oneFact))
	tenant := s.tenant(t)
	owner := s.key(t, tenant, "", "read", "write")
	rec := s.do(t, owner, http.MethodPost, "/v1/episodes", episodesBody(newSubject(t)))
	_, jobID := written(t, rec.Body.Bytes())

	missing := s.do(t, owner, http.MethodGet, "/v1/jobs/0b5f3c1e-8a52-4f0e-9d61-3f1c2a7b9e40", "")
	missingBody := missing.Body.String() // wantStatus reads the body
	wantStatus(t, missing, "GET of a job that does not exist", http.StatusNotFound, "NOT_FOUND")
	for name, key := range map[string]string{
		"another tenant":  s.key(t, s.tenant(t), "", "read"),
		"another subject": s.key(t, tenant, newSubject(t), "read"),
	} {
		theirs := s.do(t, key, http.MethodGet, "/v1/jobs/"+jobID, "")
		if theirs.Code != missing.Code || theirs.Body.String() != missingBody {
			t.Errorf("%s: %d %s, want the response to a missing job: %d %s", name, theirs.Code, theirs.Body, missing.Code, missingBody)
		}
	}
	wantStatus(t, s.do(t, owner, http.MethodGet, "/v1/jobs/not-a-uuid", ""), "GET of a malformed identifier", http.StatusNotFound, "NOT_FOUND")
}

// recallOnlyChat fails the test if it is called while recalling is set.
type recallOnlyChat struct {
	t         *testing.T
	recalling atomic.Bool
}

func (c *recallOnlyChat) Complete(context.Context, mnemo.ChatRequest) (mnemo.ChatResponse, error) {
	if c.recalling.Load() {
		c.t.Error("recall called the chat model")
	}
	return mnemo.ChatResponse{Text: oneFact}, nil
}

// ADR-0005: recall reads without a generative model, also when the subject
// has facts.
func TestRecall_NeverCallsChatModel(t *testing.T) {
	chat := &recallOnlyChat{t: t}
	s := newServer(t, chat)
	key := s.key(t, s.tenant(t), "", "read", "write")
	subject := newSubject(t)
	wantStatus(t, s.do(t, key, http.MethodPost, "/v1/episodes?wait=true", episodesBody(subject)), "POST /v1/episodes?wait=true", http.StatusOK, "")
	chat.recalling.Store(true)
	rec := s.do(t, key, http.MethodPost, "/v1/recall", recallBody(subject))
	wantStatus(t, rec, "POST /v1/recall", http.StatusOK, "")
	var got struct {
		Facts, Episodes []json.RawMessage
	}
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil || len(got.Facts) != 1 || len(got.Episodes) != 1 {
		t.Errorf("recall = %d facts and %d episodes, %v; want 1 and 1", len(got.Facts), len(got.Episodes), err)
	}
}
