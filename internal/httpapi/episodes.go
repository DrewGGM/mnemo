package httpapi

import (
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"github.com/DrewGGM/mnemo"
)

// extractionWait is the longest ?wait=true waits for the extraction
// (docs/architecture.md §7).
const extractionWait = 60 * time.Second

type episodesRequest struct {
	Subject   string        `json:"subject"`
	SessionID string        `json:"session_id"`
	Messages  []messageJSON `json:"messages"`
}

type messageJSON struct {
	Role       string    `json:"role"`
	Content    string    `json:"content"`
	OccurredAt time.Time `json:"occurred_at"`
}

type episodesResponse struct {
	EpisodeIDs []string `json:"episode_ids"`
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
	scope := scopeFor(w, r, d.Memory, req.Subject)
	if scope == nil {
		return
	}
	msgs := make([]mnemo.Message, len(req.Messages))
	for i, m := range req.Messages {
		msgs[i] = mnemo.Message{Role: m.Role, Content: m.Content, OccurredAt: m.OccurredAt}
	}
	opts := []mnemo.RememberOption{mnemo.WithSession(req.SessionID)}
	status := http.StatusAccepted
	if r.URL.Query().Get("wait") == "true" {
		opts = append(opts, mnemo.WaitForExtraction(extractionWait))
		status = http.StatusOK
	}
	res, err := scope.Remember(r.Context(), msgs, opts...)
	if errors.Is(err, mnemo.ErrExtraction) {
		// The episodes are stored: a 5xx would invite a retry that stores
		// them again. 202 says the extraction did not end (docs/architecture.md §7).
		d.Logger.Error("extraction failed", "method", r.Method, "path", r.URL.Path, "error", err)
		status, err = http.StatusAccepted, nil
	}
	if err != nil {
		d.fail(w, r, err)
		return
	}
	ids := make([]string, len(res.EpisodeIDs))
	for i, id := range res.EpisodeIDs {
		ids[i] = formatUUID(id)
	}
	d.respond(w, r, status, episodesResponse{EpisodeIDs: ids})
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
