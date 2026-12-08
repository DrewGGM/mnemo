package httpapi

import (
	"encoding/hex"
	"errors"
	"net/http"

	"github.com/DrewGGM/mnemo"
)

// getFact answers a fact the credential cannot reach exactly as one that
// does not exist, so the response does not reveal that it exists (FR-19).
func (d Deps) getFact(w http.ResponseWriter, r *http.Request) {
	id, ok := parseUUID(r.PathValue("id"))
	if !ok {
		factNotFound(w)
		return
	}
	f, err := d.Memory.Fact(r.Context(), principal(r), id)
	if errors.Is(err, mnemo.ErrNotFound) {
		factNotFound(w)
		return
	}
	if err != nil {
		d.fail(w, r, err)
		return
	}
	d.respond(w, r, http.StatusOK, toFactJSON(f))
}

func factNotFound(w http.ResponseWriter) {
	writeError(w, http.StatusNotFound, "NOT_FOUND", "fact not found")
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
