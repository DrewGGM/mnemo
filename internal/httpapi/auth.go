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

// authenticate serves next only to requests whose Authorization header
// carries a Bearer key that is valid and holds scope (read, write or
// admin), and hands next the key's principal through the request context.
// Without a valid key it answers 401 UNAUTHENTICATED, and 403 FORBIDDEN
// when the key lacks scope (FR-19). A key over its rate gets 429
// RATE_LIMITED, whatever the route; so does a failed authentication from a
// client address over its rate of failures, which never blocks a valid key.
// Each refusal is counted by reason, and logged unless it is over a rate,
// so a flood of bad keys cannot flood the log.
func (d Deps) authenticate(scope string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, ok := bearer(r.Header.Get("Authorization"))
		var p mnemo.Principal
		err := mnemo.ErrUnauthenticated
		if ok {
			p, err = d.Memory.Authenticate(r.Context(), key)
		}
		switch {
		case errors.Is(err, mnemo.ErrUnauthenticated):
			if wait := d.failures.take(clientAddr(r), d.now()); wait > 0 {
				d.Metrics.authFailure("rate_limited")
				rateLimited(w, wait)
				return
			}
			reason := "missing"
			if ok {
				reason = "invalid"
			}
			d.refuse(r, reason, nil)
			unauthenticated(w)
		case err != nil:
			d.fail(w, r, err)
		case d.withinRate(w, p):
			if !slices.Contains(p.Scopes, scope) {
				d.refuse(r, "scope", &p)
				writeError(w, http.StatusForbidden, "FORBIDDEN", "the credential lacks the "+scope+" scope")
				return
			}
			next(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
		}
	}
}

// refuse counts and logs a refused request: missing or invalid credential,
// or one without the scope or the subject the request needs. The log names
// the key by its identifier, never by its secret.
func (d Deps) refuse(r *http.Request, reason string, p *mnemo.Principal) {
	d.Metrics.authFailure(reason)
	attrs := []any{"reason", reason, "method", r.Method, "route", r.Pattern}
	if p != nil {
		attrs = append(attrs, "key_id", formatUUID(p.KeyID))
	}
	d.Logger.Warn("request refused", attrs...)
}

// withinRate spends a token of p's key, or answers 429 RATE_LIMITED and
// returns false if it has none.
func (d Deps) withinRate(w http.ResponseWriter, p mnemo.Principal) bool {
	wait := d.keys.take(string(p.KeyID[:]), d.now())
	if wait > 0 {
		rateLimited(w, wait)
	}
	return wait == 0
}

// bearer returns the credential of an Authorization header with the
// Bearer scheme, whose name is case-insensitive (RFC 9110 §11.1).
func bearer(header string) (string, bool) {
	scheme, credential, _ := strings.Cut(header, " ")
	credential = strings.TrimLeft(credential, " ")
	return credential, strings.EqualFold(scheme, "Bearer") && credential != ""
}

// principal is the principal that authenticate put in the request context.
// A handler outside authenticate gets the zero principal, whose tenant does
// not exist and so reaches no row.
func principal(r *http.Request) mnemo.Principal {
	p, _ := r.Context().Value(principalKey{}).(mnemo.Principal)
	return p
}

// scopeFor returns the memory of subject in the principal's tenant. If the
// credential is bound to another subject it answers 403 FORBIDDEN and
// returns nil.
func (d Deps) scopeFor(w http.ResponseWriter, r *http.Request, subject string) *mnemo.Scope {
	p := principal(r)
	if p.SubjectID != nil && *p.SubjectID != subject {
		d.refuse(r, "subject", &p)
		writeError(w, http.StatusForbidden, "FORBIDDEN", "the credential is bound to another subject")
		return nil
	}
	return d.Memory.Scope(p.TenantID, subject)
}
