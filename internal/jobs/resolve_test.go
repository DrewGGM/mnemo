//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DrewGGM/mnemo/internal/provider"
	"github.com/DrewGGM/mnemo/internal/store"
)

var (
	march  = time.Date(2026, 3, 10, 15, 4, 0, 0, time.UTC)
	august = time.Date(2026, 8, 2, 9, 30, 0, 0, time.UTC)
)

// writeAt stores one message in session of s, said at at, and queues its
// extraction.
func (q queue) writeAt(t *testing.T, s store.Scope, session string, at time.Time, content string) [16]byte {
	t.Helper()
	w := store.Write{SessionID: session, Extract: true, Episodes: []store.NewEpisode{
		{Role: "user", Content: content, Trust: "user", OccurredAt: at, Embedding: unitVector()},
	}}
	written, err := store.WriteEpisodes(t.Context(), q.pool, s, w)
	if err != nil || written.Job == nil {
		t.Fatalf("WriteEpisodes = %+v, %v; want an extract job", written, err)
	}
	return *written.Job
}

// livesIn is the extractor's answer for a message that says where the user
// lives, a fact per city.
func livesIn(cities ...string) string {
	facts := make([]string, len(cities))
	for i, c := range cities {
		facts[i] = fmt.Sprintf(`{"subject":"user","predicate":"lives_in","object":%q,"object_is_entity":true,
			"statement":"The user lives in %s","valid_from":"","valid_to":"","confidence":0.9,"source_seq":[1]}`, c, c)
	}
	return `{"facts":[` + strings.Join(facts, ",") + `]}`
}

// model is a scripted chat model: extraction requests get the answer of
// the cities their message names, in the order it names them, after
// extracting returns; verdict requests get the verdict function's.
type model struct {
	mu         sync.Mutex
	calls      int
	verdict    func(user string) string
	extracting func()
}

var cities = []string{"Bogota", "Medellin", "Cali"}

func (m *model) Complete(_ context.Context, req provider.ChatRequest) (provider.ChatResponse, error) {
	m.mu.Lock()
	m.calls++
	m.mu.Unlock()
	if strings.Contains(string(req.JSONSchema), `"verdicts"`) {
		return provider.ChatResponse{Text: m.verdict(req.User)}, nil
	}
	if m.extracting != nil {
		m.extracting()
	}
	var said []string
	for _, c := range cities {
		if strings.Contains(req.User, "I live in "+c) {
			said = append(said, c)
		}
	}
	slices.SortFunc(said, func(a, b string) int { return strings.Index(req.User, a) - strings.Index(req.User, b) })
	return provider.ChatResponse{Text: livesIn(said...)}, nil
}

func (m *model) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

// first answers each candidate of the verdict request with kind and the
// first fact presented for it.
func first(kind string) func(user string) string {
	return func(user string) string {
		var turn struct {
			Candidates []struct {
				Candidate int `json:"candidate"`
				Facts     []struct {
					ID string `json:"id"`
				} `json:"stored_facts"`
			} `json:"candidates"`
		}
		_ = json.Unmarshal([]byte(user), &turn)
		var items []string
		for _, c := range turn.Candidates {
			items = append(items, fmt.Sprintf(`{"candidate":%d,"verdict":%q,"targets":[%q]}`, c.Candidate, kind, c.Facts[0].ID))
		}
		return `{"verdicts":[` + strings.Join(items, ",") + `]}`
	}
}

type factRow struct {
	ID, Chain             [16]byte
	Statement, Status     string
	ValidFrom, ValidTo    *time.Time
	SupersededBy          *[16]byte
	RecordedAt, Confirmed time.Time
	InvalidatedAt         *time.Time
}

// facts returns the facts of s by statement.
func (q queue) facts(t *testing.T, s store.Scope) map[string]factRow {
	t.Helper()
	rows, err := q.admin.Query(t.Context(), `SELECT id, chain_id, statement, status, valid_from, valid_to, superseded_by,
		recorded_at, last_confirmed_at, invalidated_at FROM facts WHERE tenant_id = $1 AND subject_id = $2`, s.TenantID, s.SubjectID)
	if err != nil {
		t.Fatalf("read facts: %v", err)
	}
	defer rows.Close()
	out := map[string]factRow{}
	for rows.Next() {
		var f factRow
		if err := rows.Scan(&f.ID, &f.Chain, &f.Statement, &f.Status, &f.ValidFrom, &f.ValidTo, &f.SupersededBy,
			&f.RecordedAt, &f.Confirmed, &f.InvalidatedAt); err != nil {
			t.Fatalf("scan fact: %v", err)
		}
		out[f.Statement] = f
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read facts: %v", err)
	}
	return out
}

func (q queue) resolver(m *model) *Worker {
	return q.worker(map[string]Handler{"extract": Extract(q.pool, m, embedUnit)})
}

// The scenario of US-3 in the PRD: "lives in Bogotá" from 2026-03-10, then
// on 2026-08-02 "I moved to Medellín".
func TestFR6_SupersedeClosesValidity(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	m := &model{verdict: first("supersede")}
	w := q.resolver(m)
	q.writeAt(t, s, "s-1", march, "I live in Bogota")
	w.step(t, t.Context())
	if m.count() != 1 {
		t.Fatalf("%d model calls for the first fact, want 1: no neighbours, no verdict", m.count())
	}
	job := q.writeAt(t, s, "s-2", august, "I moved; I live in Medellin")
	w.step(t, t.Context())
	if j := q.job(t, s, job); j.Status != "done" || string(j.Result) != `{"facts": 1}` || m.count() != 3 {
		t.Fatalf("job = %s, result %s, %d model calls; want done with one fact after an extraction and a verdict", j.Status, j.Result, m.count())
	}

	facts := q.facts(t, s)
	old, now := facts["The user lives in Bogota"], facts["The user lives in Medellin"]
	if now.Status != "active" || now.ValidFrom == nil || !now.ValidFrom.Equal(august) || now.Chain != old.Chain {
		t.Errorf("Medellín = %+v; want active from %v in Bogotá's chain", now, august)
	}
	if old.Status != "superseded" || old.ValidTo == nil || !old.ValidTo.Equal(august) || old.SupersededBy == nil || *old.SupersededBy != now.ID {
		t.Errorf("Bogotá = %+v; want superseded, valid until %v and pointing to Medellín", old, august)
	}
	if old.ValidFrom == nil || !old.ValidFrom.Equal(march) {
		t.Errorf("Bogotá valid_from = %v, want %v", old.ValidFrom, march)
	}
	// now() is the start of the transaction: both changes are in the same.
	if old.InvalidatedAt == nil || !old.InvalidatedAt.Equal(now.RecordedAt) {
		t.Errorf("Bogotá invalidated at %v, Medellín recorded at %v; want the same transaction", old.InvalidatedAt, now.RecordedAt)
	}
}

func TestFR7_DuplicateDoesNotAdd(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	m := &model{verdict: first("duplicate")}
	w := q.resolver(m)
	q.writeAt(t, s, "s-1", march, "I live in Medellin")
	w.step(t, t.Context())
	before := q.facts(t, s)["The user lives in Medellin"]

	job := q.writeAt(t, s, "s-2", august, "As I said, I live in Medellin")
	w.step(t, t.Context())
	if j := q.job(t, s, job); j.Status != "done" || string(j.Result) != `{"facts": 0}` {
		t.Fatalf("job = %s, result %s; want done with no new fact", j.Status, j.Result)
	}
	facts := q.facts(t, s)
	after := facts["The user lives in Medellin"]
	if len(facts) != 1 || after.Status != "active" || after.ID != before.ID {
		t.Errorf("facts = %+v; want only the first, still active", facts)
	}
	if !after.Confirmed.After(before.Confirmed) {
		t.Errorf("last_confirmed_at = %v, want later than %v", after.Confirmed, before.Confirmed)
	}
	if m.count() != 2 {
		t.Errorf("%d model calls, want 2: the same statement is a duplicate without asking", m.count())
	}
}

// meet returns a function that the first n callers wait in until all n
// arrived; later callers pass.
func meet(n int) func() {
	var arrived sync.WaitGroup
	arrived.Add(n)
	var calls atomic.Int32
	return func() {
		if calls.Add(1) <= int32(n) {
			arrived.Done()
			arrived.Wait()
		}
	}
}

// runUntilDone runs workers, each as another process would, until every job
// of s in ids is done.
func (q queue) runUntilDone(t *testing.T, s store.Scope, ids [][16]byte, workers ...*Worker) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var running sync.WaitGroup
	for _, w := range workers {
		w.Idle = func(ctx context.Context, _ time.Duration) {
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Millisecond):
			}
		}
		running.Go(func() { w.Run(ctx) })
	}
	defer running.Wait()
	defer cancel()
	for _, id := range ids {
		for q.job(t, s, id).Status != "done" {
			if ctx.Err() != nil {
				t.Fatalf("job %x = %+v, not done in time", id, q.job(t, s, id))
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// chain checks that the facts of s are one chain whose only active fact is
// the last of order, each superseded by the next.
func (q queue) chain(t *testing.T, s store.Scope, ids [][16]byte, order ...string) {
	t.Helper()
	for _, id := range ids {
		if j := q.job(t, s, id); j.Attempts != 1 {
			t.Errorf("job %x took %d attempts, want 1: a job that finds the facts changed runs again without spending one", id, j.Attempts)
		}
	}
	facts := q.facts(t, s)
	if len(facts) != len(order) {
		t.Fatalf("facts = %+v; want %d", facts, len(order))
	}
	for i, statement := range order {
		f := facts[statement]
		if f.Chain != facts[order[0]].Chain {
			t.Errorf("fact %q is in a chain of its own: it was added instead of superseding", statement)
		}
		last := i == len(order)-1
		if last != (f.Status == "active") || !last && (f.SupersededBy == nil || *f.SupersededBy != facts[order[i+1]].ID) {
			t.Errorf("fact %q = %+v; want %s", statement, f, map[bool]string{true: "active", false: "superseded by " + order[min(i+1, len(order)-1)]}[last])
		}
	}
}

// Two processes' jobs supersede the same fact at once: the one that commits
// second finds it changed, goes back to the queue without spending its
// attempt, and supersedes the first one's fact instead.
func TestSupersede_Concurrent(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	q.writeAt(t, s, "s-1", march, "I live in Bogota")
	q.resolver(&model{}).step(t, t.Context())

	// The first two verdicts wait for each other, so both jobs plan on the
	// same state before either commits.
	wait := meet(2)
	m := &model{verdict: func(user string) string { wait(); return first("supersede")(user) }}
	ids := [][16]byte{q.writeAt(t, s, "s-2", august, "I live in Medellin"), q.writeAt(t, s, "s-3", august, "I live in Cali")}
	q.runUntilDone(t, s, ids, q.resolver(m), q.resolver(m))

	winner, loser := "The user lives in Medellin", "The user lives in Cali"
	if q.facts(t, s)[winner].Status == "active" {
		winner, loser = loser, winner
	}
	q.chain(t, s, ids, "The user lives in Bogota", winner, loser)
}

// Two processes' jobs store facts that are each other's neighbours, with
// none stored before: the second to commit finds a neighbour it did not see
// and runs again, superseding it.
func TestSupersede_ConcurrentWithoutNeighbours(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	m := &model{verdict: first("supersede"), extracting: meet(2)}
	ids := [][16]byte{q.writeAt(t, s, "s-1", august, "I live in Medellin"), q.writeAt(t, s, "s-2", august, "I live in Cali")}
	q.runUntilDone(t, s, ids, q.resolver(m), q.resolver(m))

	earlier, later := "The user lives in Medellin", "The user lives in Cali"
	if q.facts(t, s)[earlier].Status == "active" {
		earlier, later = later, earlier
	}
	q.chain(t, s, ids, earlier, later)
}

// One worker runs one extraction of a subject at a time, so the second job
// sees the first one's fact without ever finding it changed.
func TestJobs_OneExtractionPerSubjectAtATime(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	var inFlight, most atomic.Int32
	m := &model{verdict: first("supersede"), extracting: func() {
		most.Store(max(most.Load(), inFlight.Add(1)))
		time.Sleep(50 * time.Millisecond)
		inFlight.Add(-1)
	}}
	ids := [][16]byte{q.writeAt(t, s, "s-1", march, "I live in Medellin"), q.writeAt(t, s, "s-2", august, "I live in Cali")}
	w := q.resolver(m)
	w.Concurrency = 2
	q.runUntilDone(t, s, ids, w)

	if most.Load() != 1 || m.count() != 3 {
		t.Errorf("%d extractions at once, %d model calls; want 1 and 3: two extractions and one verdict", most.Load(), m.count())
	}
	q.chain(t, s, ids, "The user lives in Medellin", "The user lives in Cali")
}

// Two candidates of one batch supersede the same fact: the first does, and
// the second, whose verdict the state the first leaves no longer allows, is
// added.
func TestSupersede_TwoCandidatesOfABatchOnOneFact(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	w := q.resolver(&model{verdict: first("supersede")})
	q.writeAt(t, s, "s-1", march, "I live in Bogota")
	w.step(t, t.Context())
	job := q.writeAt(t, s, "s-2", august, "I live in Medellin; I live in Cali")
	w.step(t, t.Context())

	if j := q.job(t, s, job); j.Status != "done" || j.Attempts != 1 || string(j.Result) != `{"facts": 2}` {
		t.Fatalf("job = %s after %d attempts, result %s; want done after 1 with two facts", j.Status, j.Attempts, j.Result)
	}
	facts := q.facts(t, s)
	bogota, medellin, cali := facts["The user lives in Bogota"], facts["The user lives in Medellin"], facts["The user lives in Cali"]
	if bogota.Status != "superseded" || *bogota.SupersededBy != medellin.ID || medellin.Status != "active" {
		t.Errorf("Bogotá = %+v, Medellín = %+v; want Bogotá superseded by Medellín, active", bogota, medellin)
	}
	if cali.Status != "active" || cali.Chain == bogota.Chain {
		t.Errorf("Cali = %+v; want active in a chain of its own", cali)
	}
}

// A candidate that repeats the fact an earlier candidate of its batch
// superseded is dropped, not stored again as true.
func TestSupersede_RepeatingWhatTheBatchSupersededIsDropped(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	w := q.resolver(&model{verdict: first("supersede")})
	q.writeAt(t, s, "s-1", march, "I live in Bogota")
	w.step(t, t.Context())
	job := q.writeAt(t, s, "s-2", august, "I live in Medellin; I live in Bogota")
	w.step(t, t.Context())

	if j := q.job(t, s, job); j.Status != "done" || string(j.Result) != `{"facts": 1}` {
		t.Fatalf("job = %s, result %s; want done with one fact", j.Status, j.Result)
	}
	q.chain(t, s, nil, "The user lives in Bogota", "The user lives in Medellin")
}
