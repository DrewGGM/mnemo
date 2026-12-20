package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
)

// Limits of the HTTP boundary (TH-11). maxContentBytes matches the CHECK
// on episodes.content; the mnemo package checks the number of messages and
// the length of identifiers.
const (
	maxBodyBytes    = 1 << 20
	maxContentBytes = 32768
	maxQueryBytes   = 32768
	maxRecallTokens = 16000
	// maxFieldNameBytes cuts the name of an unknown field in the 422.
	maxFieldNameBytes = 64
	// maxFutureSkew is how far ahead of the server's clock an occurred_at
	// may be, for clients whose clock runs fast.
	maxFutureSkew = 24 * time.Hour
)

// decodeJSON reads the body into dst and, if it cannot, writes the error
// response and returns false. Only application/json is read: a web page can
// send any other body cross-origin without a CORS preflight (TH-3). Unknown
// fields are refused, so a client that sends an option the service does
// not have learns it instead of having it ignored.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "Content-Type must be application/json")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	err = dec.Decode(dst)
	if err == nil {
		err = endOfBody(dec)
	}
	var tooLarge *http.MaxBytesError
	switch {
	case err == nil:
		return true
	case errors.As(err, &tooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "request body exceeds 1 MiB")
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		// The message names the field, which the client sent itself, cut so
		// that a huge name does not come back whole.
		name := strings.TrimPrefix(err.Error(), "json: unknown field ")
		if len(name) > maxFieldNameBytes {
			name = strings.ToValidUTF8(name[:maxFieldNameBytes], "") + "..."
		}
		writeError(w, http.StatusUnprocessableEntity, "VALIDATION_FAILED", "unknown field "+name)
	default:
		writeError(w, http.StatusUnprocessableEntity, "VALIDATION_FAILED", "request body is not valid JSON for this route")
	}
	return false
}

// endOfBody fails if anything but white space follows the JSON value.
func endOfBody(dec *json.Decoder) error {
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			err = errors.New("data after the JSON value")
		}
		return err
	}
	return nil
}

// validateEpisodes checks what the mnemo package does not: the 413 for an
// oversized message, which the PRD separates from a 422, a seq sent as 0,
// which the package reads as absent, and occurred_at against the server's
// clock.
func validateEpisodes(req episodesRequest, now time.Time) error {
	latest := now.Add(maxFutureSkew)
	for i, m := range req.Messages {
		if len(m.Content) > maxContentBytes {
			return &apiError{status: http.StatusRequestEntityTooLarge, code: "PAYLOAD_TOO_LARGE",
				message: fmt.Sprintf("messages[%d].content exceeds %d bytes", i, maxContentBytes)}
		}
		if m.Seq != nil && *m.Seq < 1 {
			return &apiError{status: http.StatusUnprocessableEntity, code: "VALIDATION_FAILED",
				message: fmt.Sprintf("messages[%d].seq must be at least 1", i)}
		}
		if m.OccurredAt.After(latest) {
			return &apiError{status: http.StatusUnprocessableEntity, code: "INVALID_OCCURRED_AT",
				message: fmt.Sprintf("messages[%d].occurred_at is more than 24 h in the future", i)}
		}
	}
	return nil
}

func validateRecall(req recallRequest) error {
	switch {
	case req.MaxTokens != nil && (*req.MaxTokens < 1 || *req.MaxTokens > maxRecallTokens):
		return validationFailed("max_tokens must be between 1 and %d", maxRecallTokens)
	case len(req.Query) > maxQueryBytes:
		return validationFailed("query exceeds %d bytes", maxQueryBytes)
	case strings.ContainsRune(req.Query, 0):
		// encoding/json already replaced any invalid UTF-8; PostgreSQL
		// refuses NUL in text.
		return validationFailed("query contains a NUL character")
	}
	return nil
}
