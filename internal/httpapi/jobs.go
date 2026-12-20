package httpapi

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/DrewGGM/mnemo"
)

type jobJSON struct {
	ID         string          `json:"id"`
	Kind       string          `json:"kind"`
	Status     string          `json:"status"`
	Attempts   int             `json:"attempts"`
	Error      *string         `json:"error"`
	Result     json.RawMessage `json:"result"`
	CreatedAt  time.Time       `json:"created_at"`
	FinishedAt *time.Time      `json:"finished_at"`
}

// getJob answers a job the credential cannot reach exactly as one that does
// not exist, as getFact does (FR-19).
func (d Deps) getJob(w http.ResponseWriter, r *http.Request) {
	id, ok := parseUUID(r.PathValue("id"))
	if !ok {
		d.fail(w, r, mnemo.ErrNotFound)
		return
	}
	j, err := d.Memory.Job(r.Context(), principal(r), id)
	if err != nil {
		d.fail(w, r, err)
		return
	}
	body := jobJSON{
		ID: formatUUID(j.ID), Kind: j.Kind, Status: j.Status, Attempts: j.Attempts,
		Result: j.Result, CreatedAt: j.CreatedAt, FinishedAt: j.FinishedAt,
	}
	if j.Error != "" {
		body.Error = &j.Error
	}
	d.respond(w, r, http.StatusOK, body)
}
