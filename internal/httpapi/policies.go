package httpapi

import (
	"context"
	"net/http"

	"github.com/DrewGGM/mnemo"
)

type jobRefJSON struct {
	JobID string `json:"job_id"`
}

// postConsolidate answers POST /v1/subjects/{subject}/consolidate with the
// subject's consolidation job of the day.
func (d Deps) postConsolidate(w http.ResponseWriter, r *http.Request) {
	d.queuePolicy(w, r, (*mnemo.Scope).Consolidate)
}

// postForget answers POST /v1/subjects/{subject}/forget with the subject's
// decay job of the day.
func (d Deps) postForget(w http.ResponseWriter, r *http.Request) {
	d.queuePolicy(w, r, (*mnemo.Scope).Forget)
}

// queuePolicy queues the subject's job with queue and answers 202 with it.
func (d Deps) queuePolicy(w http.ResponseWriter, r *http.Request, queue func(*mnemo.Scope, context.Context) (mnemo.JobRef, error)) {
	scope := d.scopeFor(w, r, r.PathValue("subject"))
	if scope == nil {
		return
	}
	ref, err := queue(scope, r.Context())
	if err != nil {
		d.fail(w, r, err)
		return
	}
	d.respond(w, r, http.StatusAccepted, jobRefJSON{JobID: formatUUID(ref.ID)})
}
