//go:build integration

package jobs

import (
	"fmt"
	"testing"

	"github.com/DrewGGM/mnemo/internal/store"
)

func (q queue) forgetter(m *memoryModel) *Worker {
	return q.worker(map[string]Handler{
		"extract": Extract(q.pool, m, embedTopic),
		"forget":  Forget(),
	})
}

func (q queue) forget(t *testing.T, s store.Scope) [16]byte {
	t.Helper()
	id, err := store.QueueDailyJob(t.Context(), q.pool, s, "forget")
	if err != nil {
		t.Fatalf("QueueDailyJob: %v", err)
	}
	return id
}

// confirmedDaysAgo dates the last confirmation of the fact days ago.
func (q queue) confirmedDaysAgo(t *testing.T, s store.Scope, statement string, days int) {
	t.Helper()
	q.asAdmin(t, `UPDATE facts SET last_confirmed_at = now() - make_interval(days => $3)
		WHERE tenant_id = $1 AND statement = $2`, s.TenantID, statement, days)
}

func (q queue) recalled(t *testing.T, s store.Scope, statement string) bool {
	t.Helper()
	found, err := store.SearchFactsFTS(t.Context(), q.pool, s, statement, 40, false)
	if err != nil {
		t.Fatalf("SearchFactsFTS: %v", err)
	}
	for _, f := range found {
		if f.Statement == statement {
			return true
		}
	}
	return false
}

func TestFR15_ArchivedExcludedAndRestorable(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	m := &memoryModel{}
	w := q.forgetter(m)
	q.say(t, s, "s-1", march, "user: user|The user plays chess", "user: user|The user has a dog")
	w.drain(t)
	// Importance 0.5: under 0.05 after 300 days; the dog was confirmed
	// recently.
	q.confirmedDaysAgo(t, s, "The user plays chess", 300)
	q.confirmedDaysAgo(t, s, "The user has a dog", 20)

	job := q.forget(t, s)
	w.drain(t)
	if j := q.job(t, s, job); j.Status != "done" || string(j.Result) != `{"archived": 1}` {
		t.Fatalf("forget job = %s %s, want done with one fact archived", j.Status, j.Result)
	}
	facts := q.facts(t, s)
	chess := facts["The user plays chess"]
	if chess.Status != "archived" || chess.SupersededBy != nil || facts["The user has a dog"].Status != "active" {
		t.Fatalf("chess = %s pointing to %v, dog = %s; want chess archived by decay and the dog active",
			chess.Status, chess.SupersededBy, facts["The user has a dog"].Status)
	}
	if q.recalled(t, s, "The user plays chess") || !q.recalled(t, s, "The user has a dog") {
		t.Errorf("recall finds the archived fact, or not the active one")
	}

	q.say(t, s, "s-2", august, "user: user|The user plays chess")
	w.drain(t)
	facts = q.facts(t, s)
	again := facts["The user plays chess"]
	if again.ID != chess.ID || again.Status != "active" || !again.Confirmed.After(chess.Confirmed) || q.factCount(t, s) != 2 {
		t.Errorf("chess after being said again = %+v; want the same fact active and confirmed now, no new fact", again)
	}
	if !q.recalled(t, s, "The user plays chess") {
		t.Errorf("recall does not find the fact brought back")
	}
}

func TestFR15_PolicyReplacesDefaults(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	w := q.forgetter(&memoryModel{})
	q.say(t, s, "s-1", march, "user: user|The user plays chess")
	w.drain(t)
	// 100 days: 0.5 × 0.5^(100/90) ≈ 0.23, over the default threshold.
	q.confirmedDaysAgo(t, s, "The user plays chess", 100)
	for _, c := range []struct {
		policy   string
		archived int
	}{
		{`{}`, 0},
		{`{"decay_threshold": 0.3}`, 1},
		{`{"decay_half_life_days": 20}`, 1},
		{`{"decay_threshold": 0.3, "decay_min_age_days": 101}`, 0},
	} {
		q.asAdmin(t, "UPDATE facts SET status = 'active' WHERE tenant_id = $1", s.TenantID)
		q.asAdmin(t, "UPDATE subjects SET policy = $3::jsonb WHERE tenant_id = $1 AND id = $2", s.TenantID, s.SubjectID, c.policy)
		q.asAdmin(t, "DELETE FROM jobs WHERE tenant_id = $1 AND kind = 'forget'", s.TenantID)
		job := q.forget(t, s)
		w.drain(t)
		want := fmt.Sprintf(`{"archived": %d}`, c.archived)
		if j := q.job(t, s, job); j.Status != "done" || string(j.Result) != want {
			t.Errorf("with policy %s: forget job = %s %s, want done with %s", c.policy, j.Status, j.Result, want)
		}
	}
}

func TestFR15_InvalidDecayPolicyFails(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	w := q.forgetter(&memoryModel{})
	q.say(t, s, "s-1", march, "user: hello")
	w.drain(t)
	for _, policy := range []string{
		`{"decay_half_life_days": 0}`, `{"decay_threshold": -1}`, `{"decay_min_age_days": -1}`,
		`{"decay_min_age_days": 1.5}`, `{"decay_threshold": "high"}`,
	} {
		q.asAdmin(t, "UPDATE subjects SET policy = $3::jsonb WHERE tenant_id = $1 AND id = $2", s.TenantID, s.SubjectID, policy)
		job := q.forget(t, s)
		w.drain(t)
		if j := q.job(t, s, job); j.Status != "queued" || deref(j.Error) != "the subject's policy is not valid" {
			t.Errorf("with %s: job = %s, error %s; want a failed attempt that says the policy is not valid", policy, j.Status, deref(j.Error))
		}
		q.asAdmin(t, "DELETE FROM jobs WHERE id = $1", job)
	}
}

func TestFR15_PartialPolicyKeepsDefaults(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	w := q.forgetter(&memoryModel{})
	q.say(t, s, "s-1", march, "user: user|The user plays chess")
	w.drain(t)
	// 20 days: 0.5 × 0.5^(20/90) ≈ 0.43, under 0.9 but younger than the
	// default 30 days.
	q.confirmedDaysAgo(t, s, "The user plays chess", 20)
	for _, c := range []struct {
		policy string
		want   string
	}{
		{`{"decay_threshold": 0.9}`, `{"archived": 0}`},
		{`{"decay_threshold": 0.9, "decay_min_age_days": 10}`, `{"archived": 1}`},
	} {
		q.asAdmin(t, "UPDATE subjects SET policy = $3::jsonb WHERE tenant_id = $1 AND id = $2", s.TenantID, s.SubjectID, c.policy)
		q.asAdmin(t, "DELETE FROM jobs WHERE tenant_id = $1 AND kind = 'forget'", s.TenantID)
		job := q.forget(t, s)
		w.drain(t)
		if j := q.job(t, s, job); string(j.Result) != c.want {
			t.Errorf("with policy %s: result %s, want %s", c.policy, j.Result, c.want)
		}
	}
}

// statuses counts the facts of s by statement and status.
func (q queue) statuses(t *testing.T, s store.Scope) map[string]int {
	t.Helper()
	rows, err := q.admin.Query(t.Context(), "SELECT statement || ' ' || status FROM facts WHERE tenant_id = $1 AND subject_id = $2",
		s.TenantID, s.SubjectID)
	if err != nil {
		t.Fatalf("read facts: %v", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out[key]++
	}
	return out
}

// A candidate that contradicts an active fact supersedes it, even if it
// says again a fact that decay archived: the verdict never sees archived
// facts, and the archived one stays as it is.
func TestFR15_SupersedeLeavesTheArchivedFact(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	m := &model{verdict: first("supersede")}
	w := q.worker(map[string]Handler{"extract": Extract(q.pool, m, embedUnit), "forget": Forget()})
	q.writeAt(t, s, "s-1", march, "I live in Bogota")
	w.drain(t)
	q.confirmedDaysAgo(t, s, "The user lives in Bogota", 300)
	q.forget(t, s)
	w.drain(t)
	q.writeAt(t, s, "s-2", august, "I live in Medellin")
	w.drain(t)
	q.writeAt(t, s, "s-3", august, "I live in Bogota")
	w.drain(t)
	got := q.statuses(t, s)
	want := map[string]int{"The user lives in Bogota archived": 1, "The user lives in Medellin superseded": 1, "The user lives in Bogota active": 1}
	if len(got) != len(want) || got["The user lives in Bogota archived"] != 1 || got["The user lives in Medellin superseded"] != 1 ||
		got["The user lives in Bogota active"] != 1 {
		t.Errorf("facts = %v, want %v", got, want)
	}
	// Only active facts decay: an old superseded one stays as it is.
	q.confirmedDaysAgo(t, s, "The user lives in Medellin", 300)
	q.asAdmin(t, "DELETE FROM jobs WHERE tenant_id = $1 AND kind = 'forget'", s.TenantID)
	job := q.forget(t, s)
	w.drain(t)
	if j := q.job(t, s, job); j.Status != "done" || string(j.Result) != `{"archived": 0}` {
		t.Errorf("forget with an old superseded fact = %s %s, want done archiving nothing", j.Status, j.Result)
	}
}

// A duplicate that consolidation archived does not come back: the fact it
// points to is the one kept.
func TestFR15_MergedDuplicateStaysArchived(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	m := &memoryModel{}
	w := q.worker(map[string]Handler{"extract": Extract(q.pool, m, embedTopic), "consolidate": Consolidate(q.pool, m, embedTopic)})
	q.say(t, s, "s-1", march, "user: user|The user lives in Bogota")
	w.drain(t)
	q.say(t, s, "s-2", august, "user: user|The user resides in Bogota")
	w.drain(t)
	q.consolidate(t, s)
	w.drain(t)
	q.say(t, s, "s-3", august, "user: user|The user lives in Bogota")
	w.drain(t)
	got := q.statuses(t, s)
	if got["The user lives in Bogota archived"] != 1 || got["The user resides in Bogota active"] != 1 {
		t.Errorf("facts = %v; want the merged duplicate still archived and the kept fact active", got)
	}
}
