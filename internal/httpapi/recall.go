package httpapi

import (
	"net/http"
	"time"

	"github.com/DrewGGM/mnemo"
)

type recallRequest struct {
	Subject string `json:"subject"`
	Query   string `json:"query"`
	// MaxTokens is nil when the field is absent, which takes the default.
	MaxTokens *int `json:"max_tokens"`
	// Sources is nil when the field is absent, which searches every source.
	Sources []string `json:"sources"`
	// AsOf is nil when the field is absent, which returns the active facts.
	AsOf           *time.Time `json:"as_of"`
	IncludeHistory bool       `json:"include_history"`
	Rerank         bool       `json:"rerank"`
	// TrackAccess is nil when the field is absent, which tracks the access.
	TrackAccess *bool `json:"track_access"`
}

type recallResponse struct {
	Facts      []scoredFactJSON `json:"facts"`
	Episodes   []episodeJSON    `json:"episodes"`
	Context    string           `json:"context"`
	NoEvidence bool             `json:"no_evidence"`
	Sources    []mnemo.Source   `json:"sources"`
	Degraded   []string         `json:"degraded"`
	Usage      usageJSON        `json:"usage"`
	TimingsMS  timingsJSON      `json:"timings_ms"`
}

type usageJSON struct {
	EmbeddingTokens int `json:"embedding_tokens"`
	RerankTokens    int `json:"rerank_tokens"`
}

type factJSON struct {
	ID        string       `json:"id"`
	Statement string       `json:"statement"`
	Predicate string       `json:"predicate"`
	ValidFrom *time.Time   `json:"valid_from"`
	ValidTo   *time.Time   `json:"valid_to"`
	Status    string       `json:"status"`
	Trust     string       `json:"trust"`
	Sources   []sourceJSON `json:"sources"`
}

// scoredFactJSON is a fact of recall, which carries its fused score; GET
// /v1/facts/{id} has no query.
type scoredFactJSON struct {
	factJSON
	Score float64 `json:"score"`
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
	Fuse       int64 `json:"fuse"`
	Rerank     int64 `json:"rerank"`
	Assemble   int64 `json:"assemble"`
	Total      int64 `json:"total"`
}

func (d Deps) postRecall(w http.ResponseWriter, r *http.Request) {
	var req recallRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := validateRecall(req); err != nil {
		WriteError(w, err)
		return
	}
	scope := d.scopeFor(w, r, req.Subject)
	if scope == nil {
		return
	}
	var opts []mnemo.RecallOption
	if req.MaxTokens != nil {
		opts = append(opts, mnemo.MaxTokens(*req.MaxTokens))
	}
	if req.Sources != nil {
		sources := make([]mnemo.Source, len(req.Sources))
		for i, s := range req.Sources {
			sources[i] = mnemo.Source(s)
		}
		opts = append(opts, mnemo.Sources(sources...))
	}
	if req.AsOf != nil {
		opts = append(opts, mnemo.AsOf(*req.AsOf))
	}
	if req.IncludeHistory {
		opts = append(opts, mnemo.IncludeHistory())
	}
	if req.Rerank {
		opts = append(opts, mnemo.WithRerank())
	}
	if req.TrackAccess != nil && !*req.TrackAccess {
		opts = append(opts, mnemo.WithoutAccessTracking())
	}
	res, err := scope.Recall(r.Context(), req.Query, opts...)
	if err != nil {
		d.fail(w, r, err)
		return
	}
	d.respond(w, r, http.StatusOK, recallResponse{
		Facts:      factsJSON(res.Facts),
		Episodes:   episodesJSON(res.Episodes),
		Context:    res.Context,
		NoEvidence: res.NoEvidence,
		Sources:    res.Sources,
		Degraded:   append([]string{}, res.Degraded...),
		Usage:      usageJSON{EmbeddingTokens: res.Usage.EmbeddingTokens, RerankTokens: res.Usage.RerankTokens},
		TimingsMS: timingsJSON{
			Embed:      res.Timings.Embed.Milliseconds(),
			Candidates: res.Timings.Candidates.Milliseconds(),
			Fuse:       res.Timings.Fuse.Milliseconds(),
			Rerank:     res.Timings.Rerank.Milliseconds(),
			Assemble:   res.Timings.Assemble.Milliseconds(),
			Total:      res.Timings.Total.Milliseconds(),
		},
	})
}

func factsJSON(facts []mnemo.Fact) []scoredFactJSON {
	out := make([]scoredFactJSON, len(facts))
	for i, f := range facts {
		out[i] = scoredFactJSON{factJSON: toFactJSON(f), Score: f.Score}
	}
	return out
}

func toFactJSON(f mnemo.Fact) factJSON {
	sources := make([]sourceJSON, len(f.Sources))
	for i, s := range f.Sources {
		sources[i] = sourceJSON{SessionID: s.SessionID, Seq: s.Seq, OccurredAt: s.OccurredAt, Role: s.Role}
		if s.EpisodeID != nil {
			id := formatUUID(*s.EpisodeID)
			sources[i].EpisodeID = &id
		}
	}
	return factJSON{
		ID: formatUUID(f.ID), Statement: f.Statement, Predicate: f.Predicate, ValidFrom: f.ValidFrom,
		ValidTo: f.ValidTo, Status: f.Status, Trust: f.Trust, Sources: sources,
	}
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
