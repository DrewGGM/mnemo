package extract_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/DrewGGM/mnemo/internal/extract"
	"github.com/DrewGGM/mnemo/internal/provider"
)

// scriptedChat answers with its recorded responses in order and keeps the
// requests it received.
type scriptedChat struct {
	answers  []string
	requests []provider.ChatRequest
	err      error
}

func (c *scriptedChat) Complete(_ context.Context, req provider.ChatRequest) (provider.ChatResponse, error) {
	c.requests = append(c.requests, req)
	if c.err != nil {
		return provider.ChatResponse{}, c.err
	}
	text := c.answers[len(c.requests)-1]
	return provider.ChatResponse{Text: text, Usage: provider.Usage{InputTokens: 100, OutputTokens: 10, Model: "scripted"}}, nil
}

var (
	sessionDate = time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)
	firstAt     = time.Date(2026, 8, 2, 9, 30, 0, 0, time.UTC)
	secondAt    = time.Date(2026, 8, 2, 9, 31, 0, 0, time.UTC)
)

// window has one context message (seq 4) and two new ones (seq 5 and 6).
func window() extract.Window {
	return extract.Window{
		SessionDate: sessionDate,
		Context:     []extract.Message{{Seq: 4, Role: "assistant", Content: "Where do you live now?", OccurredAt: firstAt}},
		New: []extract.Message{
			{Seq: 5, Role: "user", Content: "I moved to Medellin", OccurredAt: firstAt},
			{Seq: 6, Role: "user", Content: "I started working as a nurse yesterday", OccurredAt: secondAt},
		},
	}
}

// fact is one item of the answer's facts array; seqs and dates vary by test.
func fact(statement, validFrom string, seqs ...int) map[string]any {
	if seqs == nil {
		seqs = []int{} // null would be a missing property
	}
	return map[string]any{
		"subject": "user", "predicate": "lives_in", "object": "Medellin", "object_is_entity": true,
		"statement": statement, "valid_from": validFrom, "valid_to": "", "confidence": 0.9, "source_seq": seqs,
	}
}

func answer(t *testing.T, facts ...map[string]any) string {
	t.Helper()
	if facts == nil {
		facts = []map[string]any{}
	}
	b, err := json.Marshal(map[string]any{"facts": facts})
	if err != nil {
		t.Fatalf("marshal answer: %v", err)
	}
	return string(b)
}

const invalidJSON = `{"facts": [{"subject": "user"`

func TestFR3_ValidAnswerCallsTheModelOnce(t *testing.T) {
	chat := &scriptedChat{answers: []string{answer(t, fact("The user lives in Medellin", "", 5))}}
	got, usage, err := extract.Extract(t.Context(), chat, window())
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(chat.requests) != 1 {
		t.Errorf("model called %d times, want 1", len(chat.requests))
	}
	want := extract.Candidate{
		Subject: "user", Predicate: "lives_in", Object: "Medellin", ObjectIsEntity: true,
		Statement: "The user lives in Medellin", ValidFrom: &firstAt, Confidence: 0.9, SourceSeq: []int{5},
	}
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Errorf("candidates = %+v, want [%+v]", got, want)
	}
	if usage.InputTokens != 100 || usage.OutputTokens != 10 {
		t.Errorf("usage = %+v, want the call's tokens", usage)
	}
}

func TestFR3_RequestCarriesExtractionSchema(t *testing.T) {
	chat := &scriptedChat{answers: []string{answer(t)}}
	if _, _, err := extract.Extract(t.Context(), chat, window()); err != nil {
		t.Fatalf("Extract: %v", err)
	}
	var schema struct {
		Required   []string `json:"required"`
		Properties struct {
			Facts struct {
				Items struct {
					Required []string `json:"required"`
				} `json:"items"`
			} `json:"facts"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(chat.requests[0].JSONSchema, &schema); err != nil {
		t.Fatalf("schema is not JSON: %v", err)
	}
	want := []string{"subject", "predicate", "object", "object_is_entity", "statement",
		"valid_from", "valid_to", "confidence", "source_seq"}
	if !reflect.DeepEqual(schema.Required, []string{"facts"}) || !reflect.DeepEqual(schema.Properties.Facts.Items.Required, want) {
		t.Errorf("schema requires %v with fact properties %v, want [facts] with %v",
			schema.Required, schema.Properties.Facts.Items.Required, want)
	}
}

func TestFR3_SystemPromptOmitsVersionLine(t *testing.T) {
	chat := &scriptedChat{answers: []string{answer(t)}}
	if _, _, err := extract.Extract(t.Context(), chat, window()); err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if system := chat.requests[0].System; system == "" || strings.HasPrefix(system, "extract_v1") {
		t.Errorf("system prompt = %q, want the prompt without its version line", system)
	}
}

type turnMessage struct {
	Seq        int    `json:"seq"`
	Role       string `json:"role"`
	OccurredAt string `json:"occurred_at"`
	Content    string `json:"content"`
}

type turn struct {
	SessionDate string        `json:"session_date"`
	Context     []turnMessage `json:"context"`
	New         []turnMessage `json:"new_messages"`
}

func TestFR3_UserTurnIsTheWindowAsJSON(t *testing.T) {
	chat := &scriptedChat{answers: []string{answer(t)}}
	if _, _, err := extract.Extract(t.Context(), chat, window()); err != nil {
		t.Fatalf("Extract: %v", err)
	}
	var got turn
	if err := json.Unmarshal([]byte(chat.requests[0].User), &got); err != nil {
		t.Fatalf("user turn is not JSON: %v", err)
	}
	want := turn{
		SessionDate: "2026-08-02 (Sunday)",
		Context:     []turnMessage{{4, "assistant", "2026-08-02T09:30:00Z", "Where do you live now?"}},
		New: []turnMessage{
			{5, "user", "2026-08-02T09:30:00Z", "I moved to Medellin"},
			{6, "user", "2026-08-02T09:31:00Z", "I started working as a nurse yesterday"},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("user turn = %+v, want %+v", got, want)
	}
}

func TestFR3_InvalidThenValidRetriesOnce(t *testing.T) {
	chat := &scriptedChat{answers: []string{invalidJSON, answer(t, fact("The user lives in Medellin", "", 5))}}
	got, usage, err := extract.Extract(t.Context(), chat, window())
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(chat.requests) != 2 {
		t.Fatalf("model called %d times, want 2", len(chat.requests))
	}
	if retry := chat.requests[1].User; !strings.HasPrefix(retry, chat.requests[0].User) ||
		!strings.Contains(retry, "the JSON ends early") {
		t.Errorf("retry user turn = %q, want the first turn followed by the parse error", retry)
	}
	if len(got) != 1 {
		t.Errorf("got %d candidates, want 1", len(got))
	}
	if usage.InputTokens != 200 || usage.OutputTokens != 20 {
		t.Errorf("usage = %+v, want both calls added up", usage)
	}
}

func TestFR3_InvalidTwiceFails(t *testing.T) {
	chat := &scriptedChat{answers: []string{invalidJSON, invalidJSON}}
	got, usage, err := extract.Extract(t.Context(), chat, window())
	if !errors.Is(err, extract.ErrInvalidOutput) {
		t.Errorf("Extract = %v, want ErrInvalidOutput", err)
	}
	if len(chat.requests) != 2 || got != nil {
		t.Errorf("model called %d times with candidates %+v, want 2 calls and none", len(chat.requests), got)
	}
	if usage.InputTokens != 200 {
		t.Errorf("usage = %+v, want both failed calls counted", usage)
	}
}

func TestFR3_AnswerOffSchemaIsInvalid(t *testing.T) {
	incomplete := fact("The user lives in Medellin", "", 5)
	delete(incomplete, "source_seq")
	for name, text := range map[string]string{
		"missing field": answer(t, incomplete),
		"unknown field": `{"facts": [], "notes": "none"}`,
		"no facts":      `{}`,
		"wrong type":    `{"facts": [{"subject": 1}]}`,
		"trailing data": answer(t) + `{}`,
	} {
		chat := &scriptedChat{answers: []string{text, text}}
		if _, _, err := extract.Extract(t.Context(), chat, window()); !errors.Is(err, extract.ErrInvalidOutput) {
			t.Errorf("%s: Extract = %v, want ErrInvalidOutput", name, err)
		}
	}
}

func TestFR3_ParseErrorDoesNotQuoteTheAnswer(t *testing.T) {
	// A json syntax error quotes only the first character, so the check
	// looks for its "Z".
	const sentinel = "Zq7secret"
	for name, text := range map[string]string{
		"unknown field": `{"facts": [], "` + sentinel + `": 1}`,
		"syntax error":  `{"facts": [] ` + sentinel + `}`,
	} {
		chat := &scriptedChat{answers: []string{text, text}}
		_, _, err := extract.Extract(t.Context(), chat, window())
		if !errors.Is(err, extract.ErrInvalidOutput) {
			t.Fatalf("%s: Extract = %v, want ErrInvalidOutput", name, err)
		}
		if strings.Contains(err.Error(), "Z") || strings.Contains(chat.requests[1].User[len(chat.requests[0].User):], "Z") {
			t.Errorf("%s: error %q or retry turn quotes the answer", name, err)
		}
	}
}

func TestFR3_ChatErrorIsNotRetried(t *testing.T) {
	chat := &scriptedChat{err: errors.New("chat: HTTP 500")}
	if _, _, err := extract.Extract(t.Context(), chat, window()); err == nil || errors.Is(err, extract.ErrInvalidOutput) {
		t.Errorf("Extract = %v, want the chat error", err)
	}
	if len(chat.requests) != 1 {
		t.Errorf("model called %d times, want 1: the provider already retries", len(chat.requests))
	}
}

func TestFR3_CandidatesWithoutValidSourceSeqDropped(t *testing.T) {
	chat := &scriptedChat{answers: []string{answer(t,
		fact("no sources", ""),
		fact("unknown seq", "", 5, 9),
		fact("context only", "", 4),
		fact("kept with context", "", 4, 6),
	)}}
	got, _, err := extract.Extract(t.Context(), chat, window())
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(got) != 1 || got[0].Statement != "kept with context" {
		t.Fatalf("candidates = %+v, want only the one with a new message among valid sources", got)
	}
	if seqs := got[0].SourceSeq; len(seqs) != 2 || seqs[0] != 4 || seqs[1] != 6 {
		t.Errorf("source_seq = %v, want [4 6]", seqs)
	}
}

func TestFR3_InvalidCandidatesDropped(t *testing.T) {
	empty := fact("", "", 5)
	badDate := fact("bad date", "last spring", 5)
	reversed := fact("reversed", "2026-08-02", 5)
	reversed["valid_to"] = "2026-01-01"
	unsure := fact("unsure", "", 5)
	unsure["confidence"] = 1.5
	longSubject := fact("long subject", "", 5)
	longSubject["subject"] = strings.Repeat("a", 257)
	longEntity := fact("long entity object", "", 5)
	longEntity["object"] = strings.Repeat("b", 257)
	marksOnly := fact("subject of combining marks", "", 5)
	marksOnly["subject"] = "\u0301\u0301"
	marksObject := fact("entity object of combining marks", "", 5)
	marksObject["object"] = "\u0301"
	atCap := fact("kept at the cap", "", 5)
	atCap["subject"], atCap["object"] = strings.Repeat("d", 256), strings.Repeat("e", 256)
	longValue := fact("kept", "", 5)
	longValue["object"], longValue["object_is_entity"] = strings.Repeat("c", 257), false
	chat := &scriptedChat{answers: []string{answer(t, empty, badDate, reversed, unsure, longSubject, longEntity, marksOnly, marksObject, atCap, longValue)}}
	got, _, err := extract.Extract(t.Context(), chat, window())
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(got) != 2 || got[0].Statement != "kept at the cap" || got[1].Statement != "kept" {
		t.Errorf("candidates = %+v, want only the valid one", got)
	}
}

func TestFR4_MissingValidFromUsesFirstSourceOccurredAt(t *testing.T) {
	chat := &scriptedChat{answers: []string{answer(t, fact("The user works as a nurse", "", 6, 5))}}
	got, _, err := extract.Extract(t.Context(), chat, window())
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(got) != 1 || got[0].ValidFrom == nil || !got[0].ValidFrom.Equal(firstAt) {
		t.Errorf("candidates = %+v, want valid_from at the occurred_at of seq 5", got)
	}
	if got[0].ValidTo != nil {
		t.Errorf("valid_to = %v, want nil", got[0].ValidTo)
	}
}

func TestFR4_ValidToBeforeOccurredAtLeavesValidFromOpen(t *testing.T) {
	ended := fact("The user lived in Bogota until 2024", "", 5)
	ended["valid_to"] = "2024-12-31"
	chat := &scriptedChat{answers: []string{answer(t, ended)}}
	got, _, err := extract.Extract(t.Context(), chat, window())
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	want := time.Date(2024, 12, 31, 0, 0, 0, 0, time.UTC)
	if len(got) != 1 || got[0].ValidFrom != nil || got[0].ValidTo == nil || !got[0].ValidTo.Equal(want) {
		t.Errorf("candidates = %+v, want one with no valid_from and valid_to %v", got, want)
	}
}

func TestFR4_ResolvedValidFromKept(t *testing.T) {
	chat := &scriptedChat{answers: []string{answer(t,
		fact("The user started working as a nurse on 2026-08-01", "2026-08-01", 6),
		fact("The user moved to Medellin at 08:00", "2026-08-02T08:00:00-05:00", 5),
	)}}
	got, _, err := extract.Extract(t.Context(), chat, window())
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d candidates, want 2", len(got))
	}
	if want := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC); got[0].ValidFrom == nil || !got[0].ValidFrom.Equal(want) {
		t.Errorf("date-only valid_from = %v, want %v", got[0].ValidFrom, want)
	}
	if want := time.Date(2026, 8, 2, 13, 0, 0, 0, time.UTC); got[1].ValidFrom == nil || !got[1].ValidFrom.Equal(want) {
		t.Errorf("timestamp valid_from = %v, want %v", got[1].ValidFrom, want)
	}
}
