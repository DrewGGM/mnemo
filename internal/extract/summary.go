package extract

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/DrewGGM/mnemo/internal/provider"
)

//go:embed prompts/summary_v1.txt
var summaryPromptFile string

var summaryPrompt = withoutVersionLine(summaryPromptFile)

const summarySchema = `{"type":"object","additionalProperties":false,"required":["summary"],"properties":{"summary":{"type":"string"}}}`

// maxSummaryBytes matches the CHECK on episodes.content in 0001_init.sql.
const maxSummaryBytes = 32768

// Summarize asks chat for the summary of msgs, the messages of one session in
// seq order, that replaces them in the memory (FR-14). An answer that does
// not follow the schema, or whose summary is empty or too long to store, is
// retried once with the error appended; a second one returns
// ErrInvalidOutput. Usage adds up every call.
func Summarize(ctx context.Context, chat ChatModel, msgs []Message) (string, provider.Usage, error) {
	req := provider.ChatRequest{System: summaryPrompt, User: summaryTurn(msgs), JSONSchema: []byte(summarySchema)}
	var summary string
	usage, err := complete(ctx, chat, req, func(text string) error {
		var answer struct {
			Summary *string `json:"summary"`
		}
		dec := json.NewDecoder(strings.NewReader(text))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&answer); err != nil {
			return decodeError(err)
		}
		if answer.Summary == nil {
			return fmt.Errorf("%w: summary is missing", ErrInvalidOutput)
		}
		s := strings.TrimSpace(*answer.Summary)
		switch {
		case !validText(s):
			return fmt.Errorf("%w: summary is empty or not valid text", ErrInvalidOutput)
		case len(s) > maxSummaryBytes:
			return fmt.Errorf("%w: summary is longer than %d bytes", ErrInvalidOutput, maxSummaryBytes)
		}
		summary = s
		return nil
	})
	if err != nil {
		return "", usage, fmt.Errorf("summarize: %w", err)
	}
	return summary, usage, nil
}

// summaryTurn encodes the session as JSON, as userTurn does a window.
func summaryTurn(msgs []Message) string {
	var date string
	if len(msgs) > 0 {
		date = msgs[0].OccurredAt.UTC().Format(sessionDateLayout)
	}
	// Marshal cannot fail on strings, ints and slices of them.
	b, _ := json.Marshal(struct {
		SessionDate string        `json:"session_date"`
		Messages    []turnMessage `json:"messages"`
	}{date, encodeMessages(msgs)})
	return string(b)
}
