package httpapi

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/DrewGGM/mnemo"
)

type principalKey struct{}

// Authenticate serves next only to requests whose Authorization header
// carries a Bearer key that is valid and holds scope (read, write or
// admin), and hands next the key's principal through the request context.
// Without a valid key it answers 401 UNAUTHENTICATED, and 403 FORBIDDEN
// when the key lacks scope (FR-19).
func (d Deps) Authenticate(scope string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, ok := bearer(r.Header.Get("Authorization"))
		if !ok {
			unauthenticated(w)
			return
		}
		p, err := d.Memory.Authenticate(r.Context(), key)
		switch {
		case errors.Is(err, mnemo.ErrUnauthenticated):
			unauthenticated(w)
		case err != nil:
			d.fail(w, r, err)
		case !slices.Contains(p.Scopes, scope):
			writeError(w, http.StatusForbidden, "FORBIDDEN", "the credential lacks the "+scope+" scope")
		default:
			next(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
		}
	}
}

// bearer returns the credential of an Authorization header with the
// Bearer scheme, whose name is case-insensitive (RFC 9110 §11.1).
func bearer(header string) (string, bool) {
	scheme, credential, _ := strings.Cut(header, " ")
	credential = strings.TrimLeft(credential, " ")
	return credential, strings.EqualFold(scheme, "Bearer") && credential != ""
}

func unauthenticated(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "a valid Bearer credential is required")
}

// principal is the principal that Authenticate put in the request context.
// A handler outside Authenticate gets the zero principal, whose tenant does
// not exist and so reaches no row.
func principal(r *http.Request) mnemo.Principal {
	p, _ := r.Context().Value(principalKey{}).(mnemo.Principal)
	return p
}

// scopeFor returns the memory of subject in the principal's tenant. If the
// credential is bound to another subject it answers 403 FORBIDDEN and
// returns nil.
func scopeFor(w http.ResponseWriter, r *http.Request, mem *mnemo.Memory, subject string) *mnemo.Scope {
	p := principal(r)
	if p.SubjectID != nil && *p.SubjectID != subject {
		writeError(w, http.StatusForbidden, "FORBIDDEN", "the credential is bound to another subject")
		return nil
	}
	return mem.Scope(p.TenantID, subject)
}
