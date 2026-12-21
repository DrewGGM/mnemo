//go:build integration

package mnemo_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo"
	"github.com/DrewGGM/mnemo/internal/httpapi"
	"github.com/DrewGGM/mnemo/internal/store/storetest"
)

const (
	zbigniewFact    = "Zbigniew is a friend of the user"
	teaFact         = "The user likes tea"
	zbigniewEpisode = "Zbigniew called me"
	weatherEpisode  = "the weather was sunny"
)

// twoOfEach stores two episodes and, from them, two facts: one of each that
// the query "Zbigniew" matches by full text and one that only a vector
// search, which returns every item, finds.
func twoOfEach(t *testing.T) (extracting, *mnemo.Scope, string) {
	t.Helper()
	chat := &scriptedChat{answers: []string{recordedAnswer(t,
		datedFact("Zbigniew", "friend_of", zbigniewFact, "", ""),
		datedFact("user", "likes", teaFact, "", ""))}}
	mem := openMemoryWithChat(t, chat)
	subject := newSubject(t)
	s := mem.Scope(devTenant, subject)
	if _, err := s.Remember(t.Context(), messages(zbigniewEpisode, weatherEpisode), mnemo.WaitForExtraction(time.Minute)); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	return mem, s, subject
}

func episodeContents(eps []mnemo.Episode) []string {
	out := make([]string, len(eps))
	for i, e := range eps {
		out[i] = e.Content
	}
	return out
}

func sameSet(got, want []string) bool {
	got, want = slices.Clone(got), slices.Clone(want)
	slices.Sort(got)
	slices.Sort(want)
	return slices.Equal(got, want)
}

func TestFR9_SourcesToggle(t *testing.T) {
	mem, s, subject := twoOfEach(t)
	all := []mnemo.Source{mnemo.SourceFactsVector, mnemo.SourceFactsFTS, mnemo.SourceFactsGraph, mnemo.SourceEpisodesVector, mnemo.SourceEpisodesFTS}
	for mask := 1; mask < 1<<len(all); mask++ {
		var sources []mnemo.Source
		for i, src := range all {
			if mask&(1<<i) != 0 {
				sources = append(sources, src)
			}
		}
		t.Run(fmt.Sprint(sources), func(t *testing.T) {
			res, err := s.Recall(t.Context(), "Zbigniew", mnemo.Sources(sources...))
			if err != nil {
				t.Fatalf("Recall: %v", err)
			}
			if !slices.Equal(res.Sources, sources) || len(res.Degraded) != 0 {
				t.Errorf("sources %v, degraded %v; want %v and none", res.Sources, res.Degraded, sources)
			}
			var facts, eps []string
			switch {
			case slices.Contains(sources, mnemo.SourceFactsVector):
				facts = []string{zbigniewFact, teaFact}
			case slices.Contains(sources, mnemo.SourceFactsFTS), slices.Contains(sources, mnemo.SourceFactsGraph):
				// The query names the entity Zbigniew, the subject of
				// this fact only, and matches its words.
				facts = []string{zbigniewFact}
			}
			switch {
			case slices.Contains(sources, mnemo.SourceEpisodesVector):
				eps = []string{zbigniewEpisode, weatherEpisode}
			case slices.Contains(sources, mnemo.SourceEpisodesFTS):
				eps = []string{zbigniewEpisode}
			}
			if got := statements(res.Facts); !sameSet(got, facts) {
				t.Errorf("facts = %q, want %q", got, facts)
			}
			if got := episodeContents(res.Episodes); !sameSet(got, eps) {
				t.Errorf("episodes = %q, want %q", got, eps)
			}
			// A fused score is a sum of 1 / (60 + rank), one term per list,
			// and an item is in at most the three lists of facts.
			for _, f := range res.Facts {
				if f.Score <= 0 || f.Score > 3.0/61 {
					t.Errorf("fact %q scores %v, not a reciprocal rank fusion score", f.Statement, f.Score)
				}
			}
			for _, e := range res.Episodes {
				if e.Score <= 0 || e.Score > 2.0/61 {
					t.Errorf("episode %q scores %v, not a reciprocal rank fusion score", e.Content, e.Score)
				}
			}
			// The item that two sources find is first.
			if len(facts) == 2 && len(res.Facts) == 2 && (slices.Contains(sources, mnemo.SourceFactsFTS) || slices.Contains(sources, mnemo.SourceFactsGraph)) && res.Facts[0].Statement != zbigniewFact {
				t.Errorf("facts = %q, want %q, which both fact sources find, first", statements(res.Facts), zbigniewFact)
			}
		})
	}

	rec := httptest.NewRecorder()
	body := `{"subject":"` + subject + `","query":"Zbigniew","sources":["facts.fts","episodes.fts"]}`
	httpapi.NewServer(httpapi.Deps{Memory: mem.Memory}).ServeHTTP(rec, jsonRequest(t, mem.adminURL, "/v1/recall", body))
	var got struct {
		Sources  []string        `json:"sources"`
		Degraded []string        `json:"degraded"`
		Timings  map[string]int  `json:"timings_ms"`
		Facts    []recalledFact  `json:"facts"`
		Episodes json.RawMessage `json:"episodes"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("POST /v1/recall: status %d, decode %v", rec.Code, err)
	}
	if !slices.Equal(got.Sources, []string{"facts.fts", "episodes.fts"}) || got.Degraded == nil || len(got.Degraded) != 0 {
		t.Errorf("sources %q, degraded %v; want the two lexical sources and []", got.Sources, got.Degraded)
	}
	if _, ok := got.Timings["fuse"]; !ok || len(got.Facts) != 1 || got.Facts[0].Statement != zbigniewFact {
		t.Errorf("timings %v, facts %+v; want a fuse stage and %q", got.Timings, got.Facts, zbigniewFact)
	}
}

// rareName stores 45 messages close to the query by vector and one, far
// from it, that has its words: the vector source's 40 candidates leave it
// out, and only the full-text source finds it.
func rareName(t *testing.T, s *mnemo.Scope) string {
	t.Helper()
	contents := make([]string, 0, 46)
	for i := range 45 {
		contents = append(contents, fmt.Sprintf("where did I meet them on day %d", i))
	}
	target := "on the long trip across the mountains with many friends and family in the old car we finally meet Zbigniew"
	remember(t, s, "s-1", append(contents, target)...)
	return target
}

func TestFR9_RareNameFoundLexically(t *testing.T) {
	s := openMemory(t).Scope(devTenant, newSubject(t))
	target := rareName(t, s)
	const query = "where did I meet Zbigniew"
	if got := episodeContents(recall(t, s, query, mnemo.Sources(mnemo.SourceEpisodesVector))); slices.Contains(got, target) {
		t.Fatalf("the vector source found the message with the rare name; the test needs one it misses")
	}
	if got := episodeContents(recall(t, s, query, mnemo.Sources(mnemo.SourceEpisodesFTS))); !slices.Equal(got, []string{target}) {
		t.Errorf("full text = %q, want only %q", got, target)
	}
	if got := episodeContents(recall(t, s, query, mnemo.MaxTokens(16000))); !slices.Contains(got, target) {
		t.Errorf("every source = %d episodes without %q", len(got), target)
	}
}

// failingRecall opens a Memory whose writes embed with FakeEmbedder and
// whose recall embedder always fails.
func failingRecall(t *testing.T) *mnemo.Memory {
	t.Helper()
	appURL, _ := storetest.IsolatedDB(t)
	pool, err := pgxpool.New(t.Context(), appURL)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	mem, err := mnemo.Open(t.Context(), pool, mnemo.Config{Embedder: mnemo.FakeEmbedder(1024), RecallEmbedder: failingEmbedder{}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return mem
}

func TestFR9_VectorDownDegradesToLexical(t *testing.T) {
	s := failingRecall(t).Scope(devTenant, newSubject(t))
	target := rareName(t, s)
	res, err := s.Recall(t.Context(), "where did I meet Zbigniew")
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if !slices.Equal(res.Degraded, []string{"vector"}) || !slices.Equal(res.Sources, []mnemo.Source{mnemo.SourceFactsFTS, mnemo.SourceFactsGraph, mnemo.SourceEpisodesFTS}) {
		t.Errorf("degraded %v, sources %v; want vector and the lexical sources", res.Degraded, res.Sources)
	}
	if got := episodeContents(res.Episodes); !slices.Equal(got, []string{target}) {
		t.Errorf("episodes = %q, want the full-text match %q", got, target)
	}
	if _, err := s.Recall(t.Context(), "where", mnemo.Sources(mnemo.SourceEpisodesVector)); err == nil {
		t.Error("Recall with only a vector source and the embedder down: no error")
	}
}

var entitiesTable = regexp.MustCompile(`\bentities\b`)

// entityQueries counts the statements that name the entities table.
type entityQueries struct{ n atomic.Int32 }

func (c *entityQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if entitiesTable.MatchString(data.SQL) {
		c.n.Add(1)
	}
	return ctx
}

func (*entityQueries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestFR9_WithoutGraphNoEntityQuery(t *testing.T) {
	appURL, _ := storetest.IsolatedDB(t)
	cfg, err := pgxpool.ParseConfig(appURL)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	counter := &entityQueries{}
	cfg.ConnConfig.Tracer = counter
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("pgxpool.NewWithConfig: %v", err)
	}
	t.Cleanup(pool.Close)
	mem, err := mnemo.Open(t.Context(), pool, mnemo.Config{Embedder: mnemo.FakeEmbedder(1024)})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	s := mem.Scope(devTenant, newSubject(t))
	remember(t, s, "s-1", "Laura works at Acme")
	without := []mnemo.Source{mnemo.SourceFactsVector, mnemo.SourceFactsFTS, mnemo.SourceEpisodesVector, mnemo.SourceEpisodesFTS}
	if _, err := s.Recall(t.Context(), "where does Laura work", mnemo.Sources(without...)); err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if n := counter.n.Load(); n != 0 {
		t.Errorf("recall without facts.graph ran %d queries on entities, want 0", n)
	}
	if _, err := s.Recall(t.Context(), "where does Laura work"); err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if n := counter.n.Load(); n == 0 {
		t.Error("recall with every source ran no query on entities; the counter does not see them")
	}
}
