package httpapi

import (
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"github.com/DrewGGM/mnemo"
)

// extractionWait is the longest ?wait=true waits for the extraction job
// (docs/architecture.md §7).
const extractionWait = 60 * time.Second

type episodesRequest struct {
	Subject   string        `json:"subject"`
	SessionID string        `json:"session_id"`
	Messages  []messageJSON `json:"messages"`
}

type messageJSON struct {
	// Seq is nil when the field is absent; 0 is invalid.
	Seq        *int      `json:"seq"`
	Role       string    `json:"role"`
	Content    string    `json:"content"`
	OccurredAt time.Time `json:"occurred_at"`
}

type episodesResponse struct {
	EpisodeIDs []string `json:"episode_ids"`
	JobID      string   `json:"job_id,omitempty"`
	// ExtractionPostponed is true when the tenant spent its daily
	// extraction tokens (AB-7).
	ExtractionPostponed bool `json:"extraction_postponed,omitempty"`
}

func (d Deps) postEpisodes(w http.ResponseWriter, r *http.Request) {
	var req episodesRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := validateEpisodes(req, time.Now()); err != nil {
		WriteError(w, err)
		return
	}
	scope := d.scopeFor(w, r, req.Subject)
	if scope == nil {
		return
	}
	res, err := scope.Remember(r.Context(), toMessages(req), d.rememberOptions(r, req)...)
	if errors.Is(err, mnemo.ErrExtraction) {
		// The episodes are stored: a 5xx would invite a retry that stores
		// them again. 202 says the extraction is not done, and the job
		// says why (docs/architecture.md §7).
		d.Logger.Warn("extraction failed", "method", r.Method, "path", r.URL.Path, "error", err)
		err = nil
	}
	if err != nil {
		d.fail(w, r, err)
		return
	}
	body := episodesResponse{EpisodeIDs: make([]string, len(res.EpisodeIDs)), ExtractionPostponed: res.ExtractionPostponed}
	for i, id := range res.EpisodeIDs {
		body.EpisodeIDs[i] = formatUUID(id)
	}
	if res.JobID != nil {
		body.JobID = formatUUID(*res.JobID)
	}
	// 200 only with ?wait=true and the extraction over.
	status := http.StatusAccepted
	if res.ExtractionDone {
		status = http.StatusOK
	}
	d.respond(w, r, status, body)
}

func toMessages(req episodesRequest) []mnemo.Message {
	msgs := make([]mnemo.Message, len(req.Messages))
	for i, m := range req.Messages {
		msgs[i] = mnemo.Message{Role: m.Role, Content: m.Content, OccurredAt: m.OccurredAt}
		if m.Seq != nil {
			msgs[i].Seq = *m.Seq
		}
	}
	return msgs
}

func (d Deps) rememberOptions(r *http.Request, req episodesRequest) []mnemo.RememberOption {
	opts := []mnemo.RememberOption{mnemo.WithSession(req.SessionID)}
	if key := r.Header.Get("Idempotency-Key"); key != "" {
		opts = append(opts, mnemo.WithIdempotencyKey(key))
	}
	if r.URL.Query().Get("wait") == "true" {
		opts = append(opts, mnemo.WaitForExtraction(d.extractionWait))
	}
	return opts
}

func formatUUID(id [16]byte) string {
	var b [36]byte
	hex.Encode(b[0:8], id[0:4])
	b[8] = '-'
	hex.Encode(b[9:13], id[4:6])
	b[13] = '-'
	hex.Encode(b[14:18], id[6:8])
	b[18] = '-'
	hex.Encode(b[19:23], id[8:10])
	b[23] = '-'
	hex.Encode(b[24:36], id[10:16])
	return string(b[:])
}
