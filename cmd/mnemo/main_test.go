package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestReadiness_LogsOnlyWhenTheAnswerChanges(t *testing.T) {
	answers := []error{errors.New("down"), errors.New("down"), nil, nil, errors.New("down")}
	var log bytes.Buffer
	check := func(context.Context) error {
		err := answers[0]
		answers = answers[1:]
		return err
	}
	ready := readiness(check, slog.New(slog.NewTextHandler(&log, nil)))
	for range 5 {
		_ = ready(t.Context())
	}
	notReady, again := strings.Count(log.String(), `msg="not ready"`), strings.Count(log.String(), `msg="ready again"`)
	if notReady != 2 || again != 1 {
		t.Errorf("over down, down, up, up, down: %d \"not ready\" and %d \"ready again\"; want 2 and 1\n%s", notReady, again, log.String())
	}
}

func TestWarnPlainHTTP_OnlyForAKeySentBeyondLoopback(t *testing.T) {
	for _, c := range []struct {
		url, key string
		warn     bool
	}{
		{"http://ollama:11434/v1", "k", true},
		{"http://10.0.0.5/v1", "k", true},
		{"http://127.0.0.1:11434/v1", "k", false},
		{"http://[::1]:11434/v1", "k", false},
		{"http://localhost/v1", "k", false},
		{"http://ollama:11434/v1", "", false},
		{"https://api.example.com/v1", "k", false},
	} {
		var log bytes.Buffer
		warnPlainHTTP(slog.New(slog.NewTextHandler(&log, nil)), "MNEMO_LLM_BASE_URL", c.url, c.key)
		if got := strings.Contains(log.String(), "unencrypted"); got != c.warn {
			t.Errorf("%s with key %q: warned %v, want %v", c.url, c.key, got, c.warn)
		}
	}
}
