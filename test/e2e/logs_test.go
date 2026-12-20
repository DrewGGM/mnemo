//go:build e2e

package e2e

import (
	"crypto/rand"
	"encoding/hex"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestLogs_NoContentLeak writes and recalls a sentinel text, then looks for
// it in the service's log and in /metrics. Requests that fail validation
// carry it too, since an error path is where content tends to leak.
func TestLogs_NoContentLeak(t *testing.T) {
	key := newKey(t)
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	sentinel := "sentinel" + hex.EncodeToString(b)
	subject := "e2e-" + hex.EncodeToString(b[:8])
	msg := map[string]string{"role": "user", "content": "my secret is " + sentinel, "occurred_at": "2026-03-10T15:04:00Z"}

	var out map[string]any
	if status := postJSON(t, key, "/v1/episodes", map[string]any{"subject": subject, "session_id": "s-1", "messages": []any{msg}}, &out); status != http.StatusAccepted {
		t.Fatalf("POST /v1/episodes = %d, want 202", status)
	}
	if status := postJSON(t, key, "/v1/recall", map[string]any{"subject": subject, "query": sentinel}, &out); status != http.StatusOK {
		t.Fatalf("POST /v1/recall = %d, want 200", status)
	}
	msg["role"] = "nobody"
	postJSON(t, key, "/v1/episodes", map[string]any{"subject": subject, "messages": []any{msg}}, &out)
	postJSON(t, key, "/v1/recall", map[string]any{"subject": subject, "query": sentinel, "max_tokens": -1}, &out)

	if metrics := get(t, "/metrics"); strings.Contains(metrics, sentinel) {
		t.Error("/metrics holds the sentinel")
	}
	cmd := exec.CommandContext(t.Context(), "docker", "compose", "logs", "--no-color", "mnemo")
	cmd.Dir = "../.."
	logs, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("docker compose logs mnemo: %v\n%s", err, logs)
	}
	if !strings.Contains(string(logs), `"msg":"serving"`) {
		t.Fatalf("the log of mnemo does not look like the service's:\n%s", logs)
	}
	if strings.Contains(string(logs), sentinel) {
		t.Error("the log of mnemo holds the sentinel")
	}
}

func get(t *testing.T, path string) string {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL()+path, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d, %v; want 200", path, resp.StatusCode, err)
	}
	return string(body)
}
