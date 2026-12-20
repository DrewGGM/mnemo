//go:build integration

package jobs

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// seedRetention gives tenant, in subject s, one row on each side of each
// threshold of the cleanup, named by the row's own marker, dated with the
// migration role as no worker can (ADR-0007, decision 2).
func (q queue) seedRetention(t *testing.T, tenant [16]byte) {
	t.Helper()
	q.asAdmin(t, "INSERT INTO subjects (tenant_id, id) VALUES ($1, 's')", tenant)
	for _, j := range []struct{ key, kind, status, age string }{
		{"done-old", "extract", "done", "31 days"},
		{"done-new", "extract", "done", "29 days"},
		{"failed-embed-old", "embed", "failed", "31 days"},
		{"failed-extract-old", "extract", "failed", "400 days"},
		{"cancelled-old", "embed", "cancelled", "31 days"},
		{"queued-old", "extract", "queued", ""},
	} {
		q.asAdmin(t, `INSERT INTO jobs (tenant_id, subject_id, kind, dedupe_key, payload, status, created_at, finished_at)
			VALUES ($1, 's', $2, $3, '{}', $4, now() - interval '500 days',
			        CASE WHEN $5 = '' THEN NULL ELSE now() - $5::interval END)`, tenant, j.kind, j.key, j.status, j.age)
	}
	for _, k := range []struct{ key, age string }{{"key-old", "25 hours"}, {"key-new", "23 hours"}} {
		q.asAdmin(t, `INSERT INTO idempotency_keys (tenant_id, subject_id, key, request_hash, episode_ids, created_at)
			VALUES ($1, 's', $2, sha256('x'), '{}', now() - $3::interval)`, tenant, k.key, k.age)
	}
	for _, u := range []struct{ model, age string }{{"usage-old", "181 days"}, {"usage-new", "179 days"}} {
		q.asAdmin(t, `INSERT INTO usage_events (tenant_id, operation, provider, model, input_tokens, output_tokens, duration_ms, created_at)
			VALUES ($1, 'recall', 'fake', $2, 1, 0, 0, now() - $3::interval)`, tenant, u.model, u.age)
	}
}

// remaining lists the markers of tenant's rows that are left.
func (q queue) remaining(t *testing.T, tenant [16]byte) string {
	t.Helper()
	var left string
	err := q.admin.QueryRow(t.Context(), `SELECT concat_ws(' ',
		(SELECT string_agg(dedupe_key, ' ' ORDER BY dedupe_key) FROM jobs WHERE tenant_id = $1),
		(SELECT string_agg(key, ' ' ORDER BY key) FROM idempotency_keys WHERE tenant_id = $1),
		(SELECT string_agg(model, ' ' ORDER BY model) FROM usage_events WHERE tenant_id = $1))`, tenant).Scan(&left)
	if err != nil {
		t.Fatalf("read the rows left: %v", err)
	}
	return left
}

func TestCleanup_DeletesOnlyExpired(t *testing.T) {
	q := newQueue(t)
	a, b := q.tenant(t), q.tenant(t)
	q.seedRetention(t, a)
	q.seedRetention(t, b)
	var log bytes.Buffer

	cleanOnce(t.Context(), q.pool, slog.New(slog.NewTextHandler(&log, nil)))

	want := "done-new failed-extract-old queued-old key-new usage-new"
	for _, tenant := range [][16]byte{a, b} {
		if got := q.remaining(t, tenant); got != want {
			t.Errorf("rows left = %q, want %q", got, want)
		}
	}
	// Three expired jobs, one key and one usage event of each tenant.
	if !strings.Contains(log.String(), "jobs=6 idempotency_keys=2 usage_events=2") {
		t.Errorf("cleanup log = %q, want the counts of both tenants", log.String())
	}
}
