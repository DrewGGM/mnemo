package httpapi

import "net/http"

type timelineJSON struct {
	Entity string     `json:"entity"`
	Facts  []factJSON `json:"facts"`
}

// getTimeline answers GET /v1/subjects/{subject}/timeline?entity=.
func (d Deps) getTimeline(w http.ResponseWriter, r *http.Request) {
	entity := r.URL.Query().Get("entity")
	if entity == "" {
		WriteError(w, validationFailed("entity is required"))
		return
	}
	scope := d.scopeFor(w, r, r.PathValue("subject"))
	if scope == nil {
		return
	}
	facts, err := scope.Timeline(r.Context(), entity)
	if err != nil {
		d.fail(w, r, err)
		return
	}
	d.respond(w, r, http.StatusOK, timelineJSON{Entity: entity, Facts: plainFactsJSON(facts)})
}
