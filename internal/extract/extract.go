// Package extract asks a chat model for the facts that the new messages of
// a session state, and checks its answer against the extraction schema.
package extract

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/DrewGGM/mnemo/internal/provider"
)

//go:embed prompts/extract_v1.txt
var promptFile string

var systemPrompt = withoutVersionLine(promptFile)

// withoutVersionLine is a prompt file without its first line, the prompt's
// version. A checkout with core.autocrlf turns its line ends into CRLF,
// which would change the text the model receives on Windows builds.
func withoutVersionLine(file string) string {
	_, text, _ := strings.Cut(strings.ReplaceAll(file, "\r\n", "\n"), "\n")
	return text
}

// schema is the answer format in the strict mode of OpenAI-compatible
// endpoints: every property required, no additional ones. Unknown dates are
// "" rather than null, which not every endpoint accepts in strict mode.
const schema = `{"type":"object","additionalProperties":false,"required":["facts"],"properties":{"facts":{"type":"array","items":{"type":"object","additionalProperties":false,
"required":["subject","predicate","object","object_is_entity","statement","valid_from","valid_to","confidence","source_seq"],
"properties":{"subject":{"type":"string"},"predicate":{"type":"string"},"object":{"type":"string"},"object_is_entity":{"type":"boolean"},
"statement":{"type":"string"},"valid_from":{"type":"string"},"valid_to":{"type":"string"},"confidence":{"type":"number"},
"source_seq":{"type":"array","items":{"type":"integer"}}}}}}}`

// maxStatementBytes matches the CHECK on facts.statement in 0002_facts.sql.
const maxStatementBytes = 2048

// maxNameBytes bounds the names that become entities, the subject and an
// entity object: entities.name_norm is a key of a btree index, whose entries
// cannot pass about 2.7 KB, and one name too long would fail its whole batch.
const maxNameBytes = 256

// ErrInvalidOutput reports that the model answered twice with text that is
// not JSON of the extraction schema.
var ErrInvalidOutput = errors.New("extraction output does not follow the schema")

// ChatModel is the chat port as the extractor calls it.
type ChatModel interface {
	Complete(ctx context.Context, req provider.ChatRequest) (provider.ChatResponse, error)
}

// Message is a stored episode of the session.
type Message struct {
	Seq        int
	Role       string
	Content    string
	OccurredAt time.Time
}

// Window is one extraction: the new messages of a session, the messages
// before them as context, and the date of the session.
type Window struct {
	SessionDate time.Time
	Context     []Message
	New         []Message
}

// Candidate is a fact the model extracted. SourceSeq is sorted, names only
// messages of the window and at least one new message. Without a date in the
// answer, ValidFrom is the occurred_at of the first source message (FR-4),
// unless ValidTo comes before it: then ValidFrom is nil, an open start.
type Candidate struct {
	Subject        string
	Predicate      string
	Object         string
	ObjectIsEntity bool
	Statement      string
	ValidFrom      *time.Time
	ValidTo        *time.Time
	Confidence     float32
	SourceSeq      []int
}

// Extract asks chat for the facts of w.New. An answer that does not follow
// the schema is retried once with the error appended; a second one returns
// ErrInvalidOutput. Candidates that break a rule of Candidate, or whose
// statement is empty or too long, are dropped. Usage adds up every call.
func Extract(ctx context.Context, chat ChatModel, w Window) ([]Candidate, provider.Usage, error) {
	req := provider.ChatRequest{System: systemPrompt, User: userTurn(w), JSONSchema: []byte(schema)}
	var cands []Candidate
	usage, err := complete(ctx, chat, req, func(text string) (err error) {
		cands, err = parse(text, w)
		return err
	})
	if err != nil {
		return nil, usage, fmt.Errorf("extract: %w", err)
	}
	return cands, usage, nil
}

// complete sends req and passes the answer to parse. An answer that parse
// rejects is asked again once, with parse's error appended; a second one
// returns that error. Usage adds up the calls.
func complete(ctx context.Context, chat ChatModel, req provider.ChatRequest, parse func(text string) error) (provider.Usage, error) {
	user := req.User
	var usage provider.Usage
	for attempt := 0; ; attempt++ {
		resp, err := chat.Complete(ctx, req)
		usage = addUsage(usage, resp.Usage)
		if err != nil {
			return usage, err
		}
		err = parse(resp.Text)
		if err == nil || attempt == 1 {
			return usage, err
		}
		req.User = user + "\n\nYour previous answer was rejected: " + err.Error() +
			"\nAnswer again with JSON that follows the schema."
	}
}

func addUsage(a, b provider.Usage) provider.Usage {
	b.InputTokens += a.InputTokens
	b.OutputTokens += a.OutputTokens
	return b
}

type turnMessage struct {
	Seq        int    `json:"seq"`
	Role       string `json:"role"`
	OccurredAt string `json:"occurred_at"`
	Content    string `json:"content"`
}

// sessionDateLayout writes the date of a session with its weekday, which
// the model needs to resolve "last Monday".
const sessionDateLayout = "2006-01-02 (Monday)"

func encodeMessages(msgs []Message) []turnMessage {
	out := make([]turnMessage, len(msgs))
	for i, m := range msgs {
		out[i] = turnMessage{Seq: m.Seq, Role: m.Role, OccurredAt: m.OccurredAt.UTC().Format(time.RFC3339), Content: m.Content}
	}
	return out
}

// userTurn encodes the window as JSON, so message content cannot forge the
// structure of the turn.
func userTurn(w Window) string {
	// Marshal cannot fail on strings, ints and slices of them.
	b, _ := json.Marshal(struct {
		SessionDate string        `json:"session_date"`
		Context     []turnMessage `json:"context"`
		New         []turnMessage `json:"new_messages"`
	}{w.SessionDate.UTC().Format(sessionDateLayout), encodeMessages(w.Context), encodeMessages(w.New)})
	return string(b)
}

// rawFact has a pointer per property, so a missing one is told apart from
// its zero value.
type rawFact struct {
	Subject        *string  `json:"subject"`
	Predicate      *string  `json:"predicate"`
	Object         *string  `json:"object"`
	ObjectIsEntity *bool    `json:"object_is_entity"`
	Statement      *string  `json:"statement"`
	ValidFrom      *string  `json:"valid_from"`
	ValidTo        *string  `json:"valid_to"`
	Confidence     *float32 `json:"confidence"`
	SourceSeq      *[]int   `json:"source_seq"`
}

// parse checks text against the schema and returns the valid candidates.
// Its errors name positions and schema properties, never text of the
// answer, because they go back to the model and up to the caller's log.
func parse(text string, w Window) ([]Candidate, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	var out struct {
		Facts *[]rawFact `json:"facts"`
	}
	if err := dec.Decode(&out); err != nil {
		return nil, decodeError(err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("%w: data after the JSON object", ErrInvalidOutput)
	}
	if out.Facts == nil {
		return nil, fmt.Errorf("%w: missing property facts", ErrInvalidOutput)
	}
	cands := make([]Candidate, 0, len(*out.Facts))
	for i, r := range *out.Facts {
		if err := r.complete(); err != nil {
			return nil, fmt.Errorf("%w: facts[%d]: %w", ErrInvalidOutput, i, err)
		}
		if c, ok := r.candidate(w); ok {
			cands = append(cands, c)
		}
	}
	return cands, nil
}

// decodeError names what is wrong with the answer without the json error's
// text, which quotes a character or key of the answer.
func decodeError(err error) error {
	var syntax *json.SyntaxError
	var wrongType *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syntax):
		return fmt.Errorf("%w: not valid JSON at byte %d", ErrInvalidOutput, syntax.Offset)
	case errors.As(err, &wrongType):
		return fmt.Errorf("%w: wrong type at %q", ErrInvalidOutput, wrongType.Field)
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return fmt.Errorf("%w: the JSON ends early", ErrInvalidOutput)
	case strings.HasPrefix(err.Error(), "json: unknown field"):
		return fmt.Errorf("%w: unknown property", ErrInvalidOutput)
	}
	return fmt.Errorf("%w: not valid JSON", ErrInvalidOutput)
}

func (r rawFact) complete() error {
	for _, p := range []struct {
		name    string
		present bool
	}{
		{"subject", r.Subject != nil}, {"predicate", r.Predicate != nil}, {"object", r.Object != nil},
		{"object_is_entity", r.ObjectIsEntity != nil}, {"statement", r.Statement != nil},
		{"valid_from", r.ValidFrom != nil}, {"valid_to", r.ValidTo != nil},
		{"confidence", r.Confidence != nil}, {"source_seq", r.SourceSeq != nil},
	} {
		if !p.present {
			return fmt.Errorf("missing property %s", p.name)
		}
	}
	return nil
}

// candidate converts a complete rawFact, or reports false if it breaks a
// rule of Candidate.
func (r rawFact) candidate(w Window) (Candidate, bool) {
	c := Candidate{
		Subject: strings.TrimSpace(*r.Subject), Predicate: strings.TrimSpace(*r.Predicate),
		Object: strings.TrimSpace(*r.Object), ObjectIsEntity: *r.ObjectIsEntity,
		Statement: strings.TrimSpace(*r.Statement), Confidence: *r.Confidence,
	}
	if !c.validValues() {
		return Candidate{}, false
	}
	var first time.Time
	var ok bool
	if c.SourceSeq, first, ok = sources(*r.SourceSeq, w); !ok {
		return Candidate{}, false
	}
	if c.ValidFrom, c.ValidTo, ok = validity(*r.ValidFrom, *r.ValidTo, first); !ok {
		return Candidate{}, false
	}
	return c, true
}

// validity parses the answer's dates and fills a missing start with first
// (FR-4) unless the end comes before it. It reports false for an unreadable
// date or an end before the start.
func validity(from, to string, first time.Time) (*time.Time, *time.Time, bool) {
	validFrom, okFrom := parseDate(from)
	validTo, okTo := parseDate(to)
	if !okFrom || !okTo {
		return nil, nil, false
	}
	if validFrom == nil && (validTo == nil || !validTo.Before(first)) {
		validFrom = &first
	}
	if validFrom != nil && validTo != nil && validTo.Before(*validFrom) {
		return nil, nil, false
	}
	return validFrom, validTo, true
}

func (c Candidate) validValues() bool {
	return validText(c.Subject, c.Predicate, c.Object, c.Statement) && len(c.Statement) <= maxStatementBytes &&
		validName(c.Subject) && (!c.ObjectIsEntity || validName(c.Object)) &&
		c.Confidence >= 0 && c.Confidence <= 1
}

// validName reports whether s fits as an entity's name: not too long, and
// not made only of what NormalizeName drops.
func validName(s string) bool {
	return len(s) <= maxNameBytes && NormalizeName(s) != ""
}

// validText reports whether every s is non-empty text that PostgreSQL
// accepts: valid UTF-8 without NUL bytes.
func validText(ss ...string) bool {
	for _, s := range ss {
		if s == "" || !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
			return false
		}
	}
	return true
}

// sources sorts and deduplicates seqs and returns them with the occurred_at
// of the first, or false unless every seq is a message of w and one is new.
func sources(seqs []int, w Window) ([]int, time.Time, bool) {
	seqs = slices.Compact(slices.Sorted(slices.Values(seqs)))
	at := make(map[int]time.Time, len(w.Context)+len(w.New))
	for _, m := range w.Context {
		at[m.Seq] = m.OccurredAt
	}
	anyNew := false
	for _, m := range w.New {
		at[m.Seq] = m.OccurredAt
		anyNew = anyNew || slices.Contains(seqs, m.Seq)
	}
	for _, s := range seqs {
		if _, ok := at[s]; !ok {
			return nil, time.Time{}, false
		}
	}
	if !anyNew {
		return nil, time.Time{}, false
	}
	return seqs, at[seqs[0]].UTC(), true
}

// parseDate reads "" as no date, YYYY-MM-DD as midnight UTC and an RFC 3339
// timestamp in UTC; anything else reports false.
func parseDate(s string) (*time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, true
	}
	for _, layout := range []string{time.DateOnly, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			t = t.UTC()
			return &t, true
		}
	}
	return nil, false
}
