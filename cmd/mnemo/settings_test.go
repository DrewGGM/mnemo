//go:build integration

package main

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/DrewGGM/mnemo/internal/store/storetest"
)

// The database of the test's own records another embedding model, so the
// shared one keeps its embed_model.
func TestSettings_ServeAndMCPStopOnEmbedModelMismatch(t *testing.T) {
	appURL, adminURL := storetest.IsolatedDB(t)
	storetest.AsAdminIn(t, adminURL, "INSERT INTO instance_settings (key, value) VALUES ('embed_model', 'other-model')")
	env := map[string]string{
		"MNEMO_DATABASE_URL": appURL,
		"MNEMO_EMBED_DIM":    "1024",
		"MNEMO_LISTEN_ADDR":  "127.0.0.1:0",
		"MNEMO_MCP_SUBJECT":  "s",
	}
	for _, cmd := range []string{"serve", "mcp"} {
		var log bytes.Buffer
		code := run([]string{cmd}, func(name string) string { return env[name] }, io.Discard, &log)
		if code == 0 || !strings.Contains(log.String(), `\"other-model\"`) || !strings.Contains(log.String(), `\"fake\"`) {
			t.Errorf("mnemo %s over vectors of another model: exit %d, log %s; want a failure naming both models", cmd, code, log.String())
		}
	}
}
