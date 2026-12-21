package provider

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

const workersAIPath = "/client/v4/accounts/acct/ai/run/@cf/baai/bge-reranker-base"

func rerank(t *testing.T, url string, docs ...string) ([]float64, Usage, error) {
	t.Helper()
	r, err := NewReranker(url, testKey)
	if err != nil {
		t.Fatalf("NewReranker: %v", err)
	}
	return r.Rerank(t.Context(), "where does Laura work", docs)
}

func TestRerank_OwnContract(t *testing.T) {
	api := newFakeAPI(t, "/rerank", answer{http.StatusOK, `{"scores":[0.2,0.9]}`})
	scores, u, err := rerank(t, api.srv.URL+"/rerank", "Laura likes tea", "Laura works at Acme")
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, api.body, `{"query":"where does Laura work","documents":["Laura likes tea","Laura works at Acme"]}`)
	if api.auth != "Bearer "+testKey {
		t.Errorf("Authorization = %q, want the bearer key", api.auth)
	}
	if !reflect.DeepEqual(scores, []float64{0.2, 0.9}) || u.Provider != "127.0.0.1" || u.Model != "" {
		t.Errorf("got scores %v and usage %+v", scores, u)
	}
}

func TestRerank_WorkersAI(t *testing.T) {
	api := newFakeAPI(t, workersAIPath, answer{http.StatusOK,
		`{"result":{"response":[{"id":1,"score":0.9},{"id":0,"score":0.2}]},"success":true,"errors":[],"messages":[]}`})
	scores, u, err := rerank(t, api.srv.URL+workersAIPath, "Laura likes tea", "Laura works at Acme")
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, api.body, `{"query":"where does Laura work","contexts":[{"text":"Laura likes tea"},{"text":"Laura works at Acme"}]}`)
	if !reflect.DeepEqual(scores, []float64{0.2, 0.9}) || u.Model != "@cf/baai/bge-reranker-base" {
		t.Errorf("got scores %v and usage %+v, want the scores in document order", scores, u)
	}
}

func TestRerank_WorkersAIRejectsMalformedAnswer(t *testing.T) {
	for name, body := range map[string]string{
		"missing":      `{"result":{"response":[{"id":0,"score":0.2}]}}`,
		"repeated":     `{"result":{"response":[{"id":0,"score":0.2},{"id":0,"score":0.9}]}}`,
		"out of range": `{"result":{"response":[{"id":0,"score":0.2},{"id":2,"score":0.9}]}}`,
		"negative":     `{"result":{"response":[{"id":0,"score":0.2},{"id":-1,"score":0.9}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			api := newFakeAPI(t, workersAIPath, answer{http.StatusOK, body})
			if _, _, err := rerank(t, api.srv.URL+workersAIPath, "a", "b"); err == nil {
				t.Error("malformed answer accepted")
			}
		})
	}
}

func TestRerank_DoesNotRetry(t *testing.T) {
	api := newFakeAPI(t, "/rerank", answer{http.StatusServiceUnavailable, ""}, answer{http.StatusOK, `{"scores":[1]}`})
	_, _, err := rerank(t, api.srv.URL+"/rerank", "a")
	if err == nil || strings.Contains(err.Error(), testKey) {
		t.Errorf("got error %v, want one without the key", err)
	}
	if n := api.requests.Load(); n != 1 {
		t.Errorf("made %d requests, want 1", n)
	}
}

func TestRerank_Config(t *testing.T) {
	if _, err := NewReranker("ftp://rerank.local", ""); err == nil {
		t.Error("ftp URL accepted")
	}
	r, err := NewReranker("http://rerank.local/rerank", "")
	if err != nil {
		t.Fatal(err)
	}
	if r.ep.timeout != 1500*time.Millisecond || r.ep.retries != 0 || r.workersAI {
		t.Errorf("timeout %s, %d retries, Workers AI %v; want 1.5s, 0 and false", r.ep.timeout, r.ep.retries, r.workersAI)
	}
}

// clock is a time that a test moves by hand.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func TestRerank_BreakerOpensAfterFiveFailures(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	b := NewBreaker(c.now)
	fail := errors.New("down")
	for i := range 4 {
		b.Record(fail)
		if !b.Allow() {
			t.Fatalf("open after %d failures, want 5", i+1)
		}
	}
	b.Record(nil)
	for range 4 {
		b.Record(fail)
	}
	if !b.Allow() {
		t.Fatal("a success did not reset the count of failures")
	}
	b.Record(fail)
	if b.Allow() {
		t.Fatal("closed after 5 failures in a row")
	}
	c.t = c.t.Add(30*time.Second - time.Nanosecond)
	if b.Allow() {
		t.Fatal("closed before 30 s")
	}
	c.t = c.t.Add(time.Nanosecond)
	if !b.Allow() {
		t.Fatal("still open after 30 s")
	}
	b.Record(fail)
	if b.Allow() {
		t.Fatal("a failure after the pause did not open it again")
	}
	c.t = c.t.Add(30 * time.Second)
	b.Record(nil)
	b.Record(fail)
	if !b.Allow() {
		t.Fatal("open after one failure that follows a success")
	}
}
