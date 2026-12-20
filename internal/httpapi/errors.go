package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/DrewGGM/mnemo"
)

// apiError is an error that a handler answers with its own status and code
// of the error envelope (docs/architecture.md §7). Its message reaches the
// client, so it never holds anything but the rule the request broke.
type apiError struct {
	status  int
	code    string
	message string
}

func (e *apiError) Error() string { return e.message }

func validationFailed(format string, args ...any) *apiError {
	return &apiError{status: http.StatusUnprocessableEntity, code: "VALIDATION_FAILED", message: fmt.Sprintf(format, args...)}
}

// WriteError answers err with the error envelope. Errors of the mnemo
// package and of validation map to their status and code; any other error
// is a 500 INTERNAL whose text is never sent, because it may hold SQL, file
// paths or the content of a request.
func WriteError(w http.ResponseWriter, err error) {
	var ae *apiError
	switch {
	case errors.As(err, &ae):
		writeError(w, ae.status, ae.code, ae.message)
	case errors.Is(err, mnemo.ErrInvalidInput):
		// The mnemo package builds these messages from field names and, for
		// an unknown source, the value the client sent.
		writeError(w, http.StatusUnprocessableEntity, "VALIDATION_FAILED", err.Error())
	case errors.Is(err, mnemo.ErrIdempotencyConflict):
		writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "the Idempotency-Key was used with another request")
	case errors.Is(err, mnemo.ErrEpisodeConflict):
		writeError(w, http.StatusConflict, "EPISODE_CONFLICT", "a message's session_id and seq are stored with another role or content")
	case errors.Is(err, mnemo.ErrNotFound):
		writeError(w, http.StatusNotFound, "NOT_FOUND", "not found")
	case errors.Is(err, mnemo.ErrUnavailable):
		writeError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "storage unavailable")
	default:
		writeError(w, http.StatusInternalServerError, "INTERNAL", "internal error")
	}
}

// fail answers err with WriteError and logs the errors that the request
// did not cause, whose text the response hides.
func (d Deps) fail(w http.ResponseWriter, r *http.Request, err error) {
	var ae *apiError
	if !errors.As(err, &ae) && !requestCaused(err) {
		d.Logger.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	}
	WriteError(w, err)
}

func unauthenticated(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "a valid Bearer credential is required")
}

type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details"`
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	// Strings and an empty map always encode.
	b, _ := json.Marshal(errorBody{Error: errorDetail{Code: code, Message: message, Details: map[string]any{}}})
	writeBody(w, status, b)
}

// respond encodes body before sending the status, so a value that JSON
// cannot hold, such as a NaN score, becomes a 500 and not a 200 with an
// empty body.
func (d Deps) respond(w http.ResponseWriter, r *http.Request, status int, body any) {
	b, err := json.Marshal(body)
	if err != nil {
		d.fail(w, r, fmt.Errorf("encode response: %w", err))
		return
	}
	writeBody(w, status, b)
}

// writeBody sends a JSON body. Responses carry memory of a person, so no
// cache keeps them, and nosniff stops a browser from reading them as
// anything but JSON.
func writeBody(w http.ResponseWriter, status int, b []byte) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n')) // the status is already sent
}

// requestCaused reports the errors of the mnemo package that the request
// caused; WriteError gives each its own code, so a new one goes in both.
func requestCaused(err error) bool {
	for _, target := range []error{mnemo.ErrInvalidInput, mnemo.ErrNotFound, mnemo.ErrConflict} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}
