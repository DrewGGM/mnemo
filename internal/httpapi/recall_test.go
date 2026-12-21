//go:build integration

package httpapi_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/DrewGGM/mnemo"
	"github.com/DrewGGM/mnemo/internal/httpapi"
	"github.com/DrewGGM/mnemo/internal/store/storetest"
)

type recalled struct {
	Facts []struct {
		Statement string `json:"statement"`
		Sources   []struct {
			EpisodeID  *string    `json:"episode_id"`
			SessionID  string     `json:"session_id"`
			Seq        int        `json:"seq"`
			OccurredAt *time.Time `json:"occurred_at"`
			Role       string     `json:"role"`
		} `json:"sources"`
	} `json:"facts"`
	Episodes   []json.RawMessage `json:"episodes"`
	Context    string            `json:"context"`
	NoEvidence *bool             `json:"no_evidence"`
}

func (s server) recall(t *testing.T, key, body string) recalled {
	t.Helper()
	rec := s.do(t, key, http.MethodPost, "/v1/recall", body)
	wantStatus(t, rec, "POST /v1/recall", http.StatusOK, "")
	var got recalled
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.NoEvidence == nil {
		t.Fatalf("decode recall: %v, no_evidence %v (%s)", err, got.NoEvidence, rec.Body)
	}
	return got
}

func TestFR11_ProvenanceOnEveryItem(t *testing.T) {
	s := newServer(t, chatWithAnswer(oneFact))
	key := s.key(t, s.tenant(t), "", "read", "write")
	subject := newSubject(t)
	rec := s.do(t, key, http.MethodPost, "/v1/episodes?wait=true", episodesBody(subject))
	wantStatus(t, rec, "POST /v1/episodes?wait=true", http.StatusOK, "")
	ids, _ := written(t, rec.Body.Bytes())
	query := `{"subject":"` + subject + `","query":"Medellin"}`
	occurred := time.Date(2026, 3, 10, 15, 4, 0, 0, time.UTC)

	check := func(when string, episodeID *string) {
		t.Helper()
		got := s.recall(t, key, query)
		if len(got.Facts) != 1 || *got.NoEvidence {
			t.Fatalf("%s: facts %+v, no_evidence %v; want the extracted fact", when, got.Facts, *got.NoEvidence)
		}
		for _, f := range got.Facts {
			if len(f.Sources) == 0 {
				t.Errorf("%s: fact %q has no source", when, f.Statement)
			}
			for _, src := range f.Sources {
				if src.SessionID != "s-1" || src.Seq != 1 || src.OccurredAt == nil || !src.OccurredAt.Equal(occurred) || src.Role != "user" {
					t.Errorf("%s: source %+v, want session s-1, seq 1, %s and user", when, src, occurred)
				}
				if (src.EpisodeID == nil) != (episodeID == nil) || (episodeID != nil && *src.EpisodeID != *episodeID) {
					t.Errorf("%s: episode_id %v, want %v", when, src.EpisodeID, episodeID)
				}
			}
		}
		if !strings.Contains(got.Context, ") user: The user lives in Medellin\n") {
			t.Errorf("%s: context %q lacks the fact", when, got.Context)
		}
	}
	check("with the episode", &ids[0])
	// Only the migrations role may delete an episode (ADR-0007, decision 4).
	storetest.AsAdminIn(t, s.adminURL, "DELETE FROM episodes WHERE id = $1", ids[0])
	check("after the episode is deleted", nil)
}

func TestFR12_NoEvidence(t *testing.T) {
	s := newServer(t, nil)
	key := s.key(t, s.tenant(t), "", "read", "write")
	subject := newSubject(t)
	wantStatus(t, s.do(t, key, http.MethodPost, "/v1/episodes", episodesBody(subject)), "POST /v1/episodes", http.StatusAccepted, "")

	// No word in common: no full-text match and a cosine similarity of the
	// fake embedder near zero.
	got := s.recall(t, key, `{"subject":"`+subject+`","query":"zebra quantum"}`)
	if !*got.NoEvidence || got.Context != "<memory></memory>" || len(got.Facts) != 0 || len(got.Episodes) != 0 {
		t.Errorf("unrelated query: %+v, want no evidence and an empty context", got)
	}
	got = s.recall(t, key, `{"subject":"`+subject+`","query":"Medellin","sources":["episodes.vector"]}`)
	if *got.NoEvidence || len(got.Episodes) != 1 || !strings.Contains(got.Context, "episode 2026-03-10 15:04 user: I moved to Medellin") {
		t.Errorf("similar query: %+v, want the episode", got)
	}
	// One word of five in common with the four of the episode: a cosine
	// similarity of 1/√20, about 0.22, under the default 0.25.
	got = s.recall(t, key, `{"subject":"`+subject+`","query":"Medellin a b c d","sources":["episodes.vector"]}`)
	if !*got.NoEvidence || len(got.Episodes) != 0 {
		t.Errorf("query at 0.22: %+v, want no evidence", got)
	}
}

func TestFR12_FactsUnderTheThresholdAreNoEvidence(t *testing.T) {
	s := newServer(t, chatWithAnswer(oneFact))
	key := s.key(t, s.tenant(t), "", "read", "write")
	subject := newSubject(t)
	wantStatus(t, s.do(t, key, http.MethodPost, "/v1/episodes?wait=true", episodesBody(subject)), "POST /v1/episodes?wait=true", http.StatusOK, "")
	// "The user lives in Medellin" has five words: one in common is 0.2 with
	// "Medellin a b c d" and 1/√5, about 0.45, with "Medellin".
	got := s.recall(t, key, `{"subject":"`+subject+`","query":"Medellin a b c d","sources":["facts.vector"]}`)
	if !*got.NoEvidence || len(got.Facts) != 0 {
		t.Errorf("query at 0.2: %+v, want no evidence", got)
	}
	got = s.recall(t, key, `{"subject":"`+subject+`","query":"Medellin","sources":["facts.vector"]}`)
	if *got.NoEvidence || len(got.Facts) != 1 {
		t.Errorf("query at 0.45: %+v, want the fact", got)
	}
}

func TestFR12_EvidenceSimilarityIsConfigurable(t *testing.T) {
	s := serverWith(t, mnemo.Config{Embedder: mnemo.FakeEmbedder(1024), EvidenceSimilarity: 0.9},
		func(d httpapi.Deps) httpapi.Deps { return d })
	key := s.key(t, s.tenant(t), "", "read", "write")
	subject := newSubject(t)
	wantStatus(t, s.do(t, key, http.MethodPost, "/v1/episodes", episodesBody(subject)), "POST /v1/episodes", http.StatusAccepted, "")
	// "Medellin" shares one of the four words of the episode: a cosine
	// similarity of 0.5, evidence under the default 0.25 but not under 0.9.
	got := s.recall(t, key, `{"subject":"`+subject+`","query":"Medellin","sources":["episodes.vector"]}`)
	if !*got.NoEvidence || len(got.Episodes) != 0 {
		t.Errorf("recall = %+v, want no evidence under 0.9", got)
	}
	got = s.recall(t, key, `{"subject":"`+subject+`","query":"Medellin"}`)
	if *got.NoEvidence || len(got.Episodes) != 1 {
		t.Errorf("recall with full text = %+v, want the full-text match as evidence", got)
	}
}

func TestFR12_UnknownSubjectIsEmpty(t *testing.T) {
	s := newServer(t, nil)
	key := s.key(t, s.tenant(t), "", "read")
	got := s.recall(t, key, `{"subject":"`+newSubject(t)+`","query":"Medellin"}`)
	if !*got.NoEvidence || got.Context != "<memory></memory>" || len(got.Facts) != 0 || len(got.Episodes) != 0 {
		t.Errorf("recall of a subject without memory = %+v, want no evidence and nothing", got)
	}
}
