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
