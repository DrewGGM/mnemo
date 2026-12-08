package httpapi

import (
	"net/http"
	"time"

	"github.com/DrewGGM/mnemo"
)

type recallRequest struct {
	Subject   string `json:"subject"`
	Query     string `json:"query"`
	MaxTokens int    `json:"max_tokens"`
	// Sources is nil when the field is absent, which searches every source.
	Sources []string `json:"sources"`
}

type recallResponse struct {
	Facts     []factJSON    `json:"facts"`
	Episodes  []episodeJSON `json:"episodes"`
	TimingsMS timingsJSON   `json:"timings_ms"`
}

type factJSON struct {
	ID        string       `json:"id"`
	Statement string       `json:"statement"`
	Predicate string       `json:"predicate"`
	ValidFrom *time.Time   `json:"valid_from"`
	ValidTo   *time.Time   `json:"valid_to"`
	Status    string       `json:"status"`
	Trust     string       `json:"trust"`
	Score     float64      `json:"score"`
	Sources   []sourceJSON `json:"sources"`
}

// sourceJSON has a null episode_id once the episode no longer exists
// (ADR-0007, decision 4).
type sourceJSON struct {
	EpisodeID  *string   `json:"episode_id"`
	SessionID  string    `json:"session_id"`
	Seq        int       `json:"seq"`
	OccurredAt time.Time `json:"occurred_at"`
	Role       string    `json:"role"`
}

type episodeJSON struct {
	ID         string    `json:"id"`
	SessionID  string    `json:"session_id"`
	Seq        int       `json:"seq"`
	Role       string    `json:"role"`
	Content    string    `json:"content"`
	OccurredAt time.Time `json:"occurred_at"`
	Score      float64   `json:"score"`
}

type timingsJSON struct {
	Embed      int64 `json:"embed"`
	Candidates int64 `json:"candidates"`
	Total      int64 `json:"total"`
}

func (d Deps) postRecall(w http.ResponseWriter, r *http.Request) {
	var req recallRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	var opts []mnemo.RecallOption
	if req.MaxTokens != 0 {
		opts = append(opts, mnemo.MaxTokens(req.MaxTokens))
	}
	if req.Sources != nil {
		sources := make([]mnemo.Source, len(req.Sources))
		for i, s := range req.Sources {
			sources[i] = mnemo.Source(s)
		}
		opts = append(opts, mnemo.Sources(sources...))
	}
	res, err := d.Memory.Scope(devTenant, req.Subject).Recall(r.Context(), req.Query, opts...)
	if err != nil {
		d.fail(w, r, err)
		return
	}
	d.respond(w, r, http.StatusOK, recallResponse{
		Facts:    factsJSON(res.Facts),
		Episodes: episodesJSON(res.Episodes),
		TimingsMS: timingsJSON{
			Embed:      res.Timings.Embed.Milliseconds(),
			Candidates: res.Timings.Candidates.Milliseconds(),
			Total:      res.Timings.Total.Milliseconds(),
		},
	})
}

func factsJSON(facts []mnemo.Fact) []factJSON {
	out := make([]factJSON, len(facts))
	for i, f := range facts {
		sources := make([]sourceJSON, len(f.Sources))
		for j, s := range f.Sources {
			sources[j] = sourceJSON{SessionID: s.SessionID, Seq: s.Seq, OccurredAt: s.OccurredAt, Role: s.Role}
			if s.EpisodeID != nil {
				id := formatUUID(*s.EpisodeID)
				sources[j].EpisodeID = &id
			}
		}
		out[i] = factJSON{
			ID: formatUUID(f.ID), Statement: f.Statement, Predicate: f.Predicate, ValidFrom: f.ValidFrom,
			ValidTo: f.ValidTo, Status: f.Status, Trust: f.Trust, Score: f.Score, Sources: sources,
		}
	}
	return out
}

func episodesJSON(eps []mnemo.Episode) []episodeJSON {
	out := make([]episodeJSON, len(eps))
	for i, e := range eps {
		out[i] = episodeJSON{
			ID:         formatUUID(e.ID),
			SessionID:  e.SessionID,
			Seq:        e.Seq,
			Role:       e.Role,
			Content:    e.Content,
			OccurredAt: e.OccurredAt,
			Score:      e.Score,
		}
	}
	return out
}
