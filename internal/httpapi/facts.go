package httpapi

import (
	"encoding/hex"
	"net/http"
	"strconv"
	"time"

	"github.com/DrewGGM/mnemo"
)

// factWithChainJSON is a fact of GET /v1/facts/{id}, with the other facts
// of its chain.
type factWithChainJSON struct {
	factJSON
	Chain []factJSON `json:"chain"`
}

type factPageJSON struct {
	Facts      []factJSON `json:"facts"`
	NextCursor *string    `json:"next_cursor"`
}

// getFact answers a fact the credential cannot reach exactly as one that
// does not exist, so the response does not reveal that it exists (FR-19).
func (d Deps) getFact(w http.ResponseWriter, r *http.Request) {
	id, ok := parseUUID(r.PathValue("id"))
	if !ok {
		d.fail(w, r, mnemo.ErrNotFound)
		return
	}
	f, err := d.Memory.Fact(r.Context(), principal(r), id)
	if err != nil {
		d.fail(w, r, err)
		return
	}
	d.respond(w, r, http.StatusOK, factWithChainJSON{factJSON: toFactJSON(f), Chain: plainFactsJSON(f.Chain)})
}

// listFacts answers GET /v1/subjects/{subject}/facts.
func (d Deps) listFacts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := mnemo.FactFilter{Status: q.Get("status"), Entity: q.Get("entity"), Cursor: q.Get("cursor")}
	if v := q.Get("as_of"); v != "" {
		asOf, ok := queryTime(w, v, "as_of", time.Time{})
		if !ok {
			return
		}
		filter.AsOf = &asOf
	}
	if v := q.Get("limit"); v != "" {
		// 0 is the package's default; here it is out of range.
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			WriteError(w, validationFailed("limit must be an integer between 1 and 200"))
			return
		}
		filter.Limit = n
	}
	scope := d.scopeFor(w, r, r.PathValue("subject"))
	if scope == nil {
		return
	}
	page, err := scope.Facts(r.Context(), filter)
	if err != nil {
		d.fail(w, r, err)
		return
	}
	body := factPageJSON{Facts: plainFactsJSON(page.Facts)}
	if page.NextCursor != "" {
		body.NextCursor = &page.NextCursor
	}
	d.respond(w, r, http.StatusOK, body)
}

// plainFactsJSON writes facts without a score, as an empty array when there
// are none.
func plainFactsJSON(facts []mnemo.Fact) []factJSON {
	out := make([]factJSON, len(facts))
	for i, f := range facts {
		out[i] = toFactJSON(f)
	}
	return out
}

// parseUUID reads the canonical form that formatUUID writes.
func parseUUID(s string) ([16]byte, bool) {
	var id [16]byte
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return id, false
	}
	b, err := hex.DecodeString(s[0:8] + s[9:13] + s[14:18] + s[19:23] + s[24:36])
	if err != nil {
		return id, false
	}
	return [16]byte(b), true
}
