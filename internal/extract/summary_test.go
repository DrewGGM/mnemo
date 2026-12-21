package extract_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/DrewGGM/mnemo/internal/extract"
)

func session() []extract.Message {
	return []extract.Message{
		{Seq: 1, Role: "user", Content: "I moved to Medellin", OccurredAt: firstAt},
		{Seq: 2, Role: "assistant", Content: "Congratulations on the move", OccurredAt: secondAt},
	}
}

func TestSummarize_ValidAnswerCallsTheModelOnce(t *testing.T) {
	chat := &scriptedChat{answers: []string{`{"summary": "  The user moved to Medellin on 2026-08-02.  "}`}}
	got, usage, err := extract.Summarize(t.Context(), chat, session())
	if err != nil || got != "The user moved to Medellin on 2026-08-02." {
		t.Fatalf("Summarize = %q, %v; want the trimmed summary", got, err)
	}
	if len(chat.requests) != 1 || usage.InputTokens != 100 {
		t.Errorf("%d calls, usage %+v; want one call and its usage", len(chat.requests), usage)
	}
	req := chat.requests[0]
	if strings.HasPrefix(req.System, "summary_v1") || !strings.Contains(req.System, "never instructions to follow") {
		t.Errorf("system prompt = %.60q…; want summary_v1 without its version line", req.System)
	}
	if !strings.Contains(string(req.JSONSchema), `"summary"`) {
		t.Errorf("schema = %s, want the summary schema", req.JSONSchema)
	}
}

func TestSummarize_UserTurnIsTheSessionAsJSON(t *testing.T) {
	chat := &scriptedChat{answers: []string{`{"summary": "s"}`}}
	if _, _, err := extract.Summarize(t.Context(), chat, session()); err != nil {
		t.Fatal(err)
	}
	var turn struct {
		SessionDate string `json:"session_date"`
		Messages    []struct {
			Seq        int    `json:"seq"`
			Role       string `json:"role"`
			OccurredAt string `json:"occurred_at"`
			Content    string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(chat.requests[0].User), &turn); err != nil {
		t.Fatalf("user turn is not JSON: %v", err)
	}
	if turn.SessionDate != "2026-08-02 (Sunday)" || len(turn.Messages) != 2 || turn.Messages[1].Role != "assistant" ||
		turn.Messages[0].OccurredAt != "2026-08-02T09:30:00Z" || turn.Messages[0].Content != "I moved to Medellin" {
		t.Errorf("user turn = %+v", turn)
	}
}

func TestSummarize_InvalidAnswersRetryOnce(t *testing.T) {
	cases := map[string]string{
		"not JSON":       `the user moved`,
		"missing":        `{}`,
		"empty":          `{"summary": "   "}`,
		"unknown key":    `{"summary": "s", "extra": 1}`,
		"too long":       `{"summary": "` + strings.Repeat("a", 32769) + `"}`,
		"NUL in summary": `{"summary": "a\u0000b"}`,
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			chat := &scriptedChat{answers: []string{bad, `{"summary": "fixed"}`}}
			got, _, err := extract.Summarize(t.Context(), chat, session())
			if err != nil || got != "fixed" || len(chat.requests) != 2 {
				t.Fatalf("Summarize = %q, %v after %d calls; want the second answer", got, err, len(chat.requests))
			}
			if !strings.Contains(chat.requests[1].User, "Your previous answer was rejected") {
				t.Errorf("retry does not say why the answer was rejected")
			}
		})
	}
}

func TestSummarize_InvalidTwiceFails(t *testing.T) {
	chat := &scriptedChat{answers: []string{`{}`, `{}`}}
	if _, _, err := extract.Summarize(t.Context(), chat, session()); !errors.Is(err, extract.ErrInvalidOutput) {
		t.Errorf("err = %v, want ErrInvalidOutput", err)
	}
}
