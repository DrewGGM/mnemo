package httpapi

import (
	"net/http"
	"time"
)

// defaultUsageWindow is how far before to GET /v1/usage reads without from.
const defaultUsageWindow = 24 * time.Hour

type usageResponse struct {
	GroupBy string           `json:"group_by"`
	From    time.Time        `json:"from"`
	To      time.Time        `json:"to"`
	Groups  []usageGroupJSON `json:"groups"`
}

type usageGroupJSON struct {
	Key          string `json:"key"`
	Calls        int64  `json:"calls"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
}

// getUsage answers the model calls of the credential's tenant, or of its
// subject when the credential is bound to one (FR-23).
func (d Deps) getUsage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	to, ok := queryTime(w, q.Get("to"), "to", d.now())
	if !ok {
		return
	}
	from, ok := queryTime(w, q.Get("from"), "from", to.Add(-defaultUsageWindow))
	if !ok {
		return
	}
	groupBy := q.Get("group_by")
	if groupBy == "" {
		groupBy = "operation"
	}
	groups, err := d.Memory.UsageReport(r.Context(), principal(r), from, to, groupBy)
	if err != nil {
		d.fail(w, r, err)
		return
	}
	body := usageResponse{GroupBy: groupBy, From: from.UTC(), To: to.UTC(), Groups: make([]usageGroupJSON, len(groups))}
	for i, g := range groups {
		body.Groups[i] = usageGroupJSON(g)
	}
	d.respond(w, r, http.StatusOK, body)
}

// queryTime parses an RFC 3339 time of the query, or returns def when it is
// absent. A malformed one is answered with 422 VALIDATION_FAILED.
func queryTime(w http.ResponseWriter, value, name string, def time.Time) (time.Time, bool) {
	if value == "" {
		return def, true
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		WriteError(w, validationFailed("%s must be an RFC 3339 time", name))
		return time.Time{}, false
	}
	return t, true
}
