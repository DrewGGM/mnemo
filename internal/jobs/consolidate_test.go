//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DrewGGM/mnemo/internal/provider"
	"github.com/DrewGGM/mnemo/internal/store"
)

// memoryModel is a scripted chat model for consolidation. An extraction
// gets one fact per new message written "entity|statement"; a verdict adds
// every candidate; a summary request gets a summary naming how many
// messages it read.
type memoryModel struct {
	mu        sync.Mutex
	summaries []string
	// summarizing, if not nil, runs before a summary is answered.
	summarizing func()
}

func (m *memoryModel) Complete(_ context.Context, req provider.ChatRequest) (provider.ChatResponse, error) {
	schema := string(req.JSONSchema)
	switch {
	case strings.Contains(schema, `"verdicts"`):
		return provider.ChatResponse{Text: addAll(req.User)}, nil
	case strings.Contains(schema, `"summary"`):
		m.mu.Lock()
		m.summaries = append(m.summaries, req.User)
		m.mu.Unlock()
		if m.summarizing != nil {
			m.summarizing()
		}
		var turn struct {
			Messages []json.RawMessage `json:"messages"`
		}
		_ = json.Unmarshal([]byte(req.User), &turn)
		return provider.ChatResponse{Text: fmt.Sprintf(`{"summary":"A summary of %d messages"}`, len(turn.Messages))}, nil
	}
	var turn struct {
		New []struct {
			Seq     int    `json:"seq"`
			Content string `json:"content"`
		} `json:"new_messages"`
	}
	_ = json.Unmarshal([]byte(req.User), &turn)
	var facts []string
	for _, msg := range turn.New {
		entity, statement, ok := strings.Cut(msg.Content, "|")
		if ok {
			facts = append(facts, fmt.Sprintf(`{"subject":%q,"predicate":"says","object":%q,"object_is_entity":false,
				"statement":%q,"valid_from":"","valid_to":"","confidence":0.9,"source_seq":[%d]}`, entity, statement, statement, msg.Seq))
		}
	}
	return provider.ChatResponse{Text: `{"facts":[` + strings.Join(facts, ",") + `]}`}, nil
}

func addAll(user string) string {
	var turn struct {
		Candidates []struct {
			Candidate int `json:"candidate"`
		} `json:"candidates"`
	}
	_ = json.Unmarshal([]byte(user), &turn)
	items := make([]string, len(turn.Candidates))
	for i, c := range turn.Candidates {
		items[i] = fmt.Sprintf(`{"candidate":%d,"verdict":"add","targets":[]}`, c.Candidate)
	}
	return `{"verdicts":[` + strings.Join(items, ",") + `]}`
}

// topics are the words that give a text its own direction in embedTopic.
var topics = []string{"Bogota", "cats", "dog", "chess", "novels"}

// embedTopic gives a text the direction of the first topic it names, or one
// of its own if it names none, so that only texts of one topic are
// duplicates of each other.
func embedTopic(_ context.Context, texts []string) ([][]float32, error) {
	vecs := make([][]float32, len(texts))
	for i, text := range texts {
		vecs[i] = make([]float32, 1024)
		dir := len(topics)
		for j, topic := range topics {
			if strings.Contains(text, topic) {
				dir = j
				break
			}
		}
		vecs[i][dir] = 1
	}
	return vecs, nil
}

func (q queue) consolidator(m *memoryModel) *Worker {
	return q.worker(map[string]Handler{
		"extract":     Extract(q.pool, m, embedTopic),
		"consolidate": Consolidate(q.pool, m, embedTopic),
	})
}

// drain runs the ready jobs until none is left.
func (w *Worker) drain(t *testing.T) {
	t.Helper()
	for w.step(t, t.Context()) {
	}
}

// say stores messages in session of s, each "role: content", said at at,
// and queues their extraction.
func (q queue) say(t *testing.T, s store.Scope, session string, at time.Time, msgs ...string) [16]byte {
	t.Helper()
	w := store.Write{SessionID: session, Extract: true}
	for _, msg := range msgs {
		role, content, _ := strings.Cut(msg, ": ")
		trust := role
		if role == "tool" {
			trust = "untrusted"
		}
		w.Episodes = append(w.Episodes, store.NewEpisode{Role: role, Content: content, Trust: trust, OccurredAt: at, Embedding: unitVector()})
	}
	written, err := store.WriteEpisodes(t.Context(), q.pool, s, w)
	if err != nil || written.Job == nil {
		t.Fatalf("WriteEpisodes = %+v, %v; want an extract job", written, err)
	}
	return *written.Job
}

func (q queue) consolidate(t *testing.T, s store.Scope) [16]byte {
	t.Helper()
	id, err := store.QueueDailyJob(t.Context(), q.pool, s, "consolidate")
	if err != nil {
		t.Fatalf("QueueDailyJob: %v", err)
	}
	return id
}

type episodeRow struct {
	ID         [16]byte
	Seq        int
	Role       string
	Content    string
	Trust      string
	OccurredAt time.Time
	Embedded   bool
}

// episodes returns the episodes of session of s in seq order.
func (q queue) episodes(t *testing.T, s store.Scope, session string) []episodeRow {
	t.Helper()
	rows, err := q.admin.Query(t.Context(), `SELECT id, seq, role, content, trust, occurred_at, embedding IS NOT NULL FROM episodes
		WHERE tenant_id = $1 AND subject_id = $2 AND session_id = $3 ORDER BY seq`, s.TenantID, s.SubjectID, session)
	if err != nil {
		t.Fatalf("read episodes: %v", err)
	}
	defer rows.Close()
	var out []episodeRow
	for rows.Next() {
		var e episodeRow
		if err := rows.Scan(&e.ID, &e.Seq, &e.Role, &e.Content, &e.Trust, &e.OccurredAt, &e.Embedded); err != nil {
			t.Fatalf("scan episode: %v", err)
		}
		out = append(out, e)
	}
	return out
}

// sourcesOf returns the sources of the fact as recall attaches them.
func (q queue) sourcesOf(t *testing.T, s store.Scope, statement string) []store.FactSource {
	t.Helper()
	found, err := store.SearchFactsFTS(t.Context(), q.pool, s, statement, 40, true)
	if err != nil {
		t.Fatalf("SearchFactsFTS: %v", err)
	}
	for _, f := range found {
		if f.Statement == statement {
			return f.Sources
		}
	}
	t.Fatalf("no fact %q among %d found", statement, len(found))
	return nil
}

func TestFR13_MergeKeepsProvenance(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	m := &memoryModel{}
	w := q.consolidator(m)
	q.say(t, s, "s-1", march, "user: user|The user lives in Bogota")
	w.drain(t)
	q.say(t, s, "s-2", august, "user: user|The user resides in Bogota")
	q.say(t, s, "s-3", august, "user: user|The user likes cats")
	q.say(t, s, "s-4", august, "user: Ana|Ana lives in Bogota")
	w.drain(t)
	if n := q.factCount(t, s); n != 4 {
		t.Fatalf("%d facts before consolidating, want 4", n)
	}

	job := q.consolidate(t, s)
	w.drain(t)
	if j := q.job(t, s, job); j.Status != "done" || string(j.Result) != `{"archived": 1, "summaries_queued": 0}` {
		t.Fatalf("consolidate job = %s %s, want done with one fact archived", j.Status, j.Result)
	}
	facts := q.facts(t, s)
	kept, old := facts["The user resides in Bogota"], facts["The user lives in Bogota"]
	if kept.Status != "active" || old.Status != "archived" || old.SupersededBy == nil || *old.SupersededBy != kept.ID {
		t.Errorf("kept = %s, old = %s pointing to %v; want the most recent active and the other archived pointing to it",
			kept.Status, old.Status, old.SupersededBy)
	}
	if old.InvalidatedAt != nil || old.ValidTo != nil {
		t.Errorf("archived duplicate invalidated at %v, valid to %v; want both open: it did not stop being true", old.InvalidatedAt, old.ValidTo)
	}
	for _, other := range []string{"The user likes cats", "Ana lives in Bogota"} {
		if facts[other].Status != "active" {
			t.Errorf("%q = %s, want active: not a duplicate of the same entity", other, facts[other].Status)
		}
	}
	var sessions []string
	for _, src := range q.sourcesOf(t, s, "The user resides in Bogota") {
		sessions = append(sessions, fmt.Sprintf("%s/%d/%s", src.SessionID, src.Seq, src.Role))
	}
	if got := strings.Join(sessions, " "); got != "s-1/1/user s-2/1/user" {
		t.Errorf("sources of the kept fact = %s, want both sessions", got)
	}
}

func TestFR13_TrustNeverMerges(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	w := q.consolidator(&memoryModel{})
	q.say(t, s, "s-1", march, "user: user|The user lives in Bogota")
	w.drain(t)
	q.say(t, s, "s-2", august, "tool: user|The user resides in Bogota")
	w.drain(t)
	job := q.consolidate(t, s)
	w.drain(t)
	if j := q.job(t, s, job); j.Status != "done" || string(j.Result) != `{"archived": 0, "summaries_queued": 0}` {
		t.Fatalf("consolidate job = %s %s, want done without archiving", j.Status, j.Result)
	}
	for statement, f := range q.facts(t, s) {
		if f.Status != "active" {
			t.Errorf("%q = %s; want active: an untrusted duplicate never archives a trusted fact", statement, f.Status)
		}
	}
}

// retention sets the subject's policy and dates its episodes as stored a
// year ago, so that their occurred_at decides which sessions are old.
func (q queue) retention(t *testing.T, s store.Scope, policy string) {
	t.Helper()
	q.asAdmin(t, "UPDATE subjects SET policy = $3::jsonb WHERE tenant_id = $1 AND id = $2", s.TenantID, s.SubjectID, policy)
	q.asAdmin(t, "UPDATE episodes SET recorded_at = recorded_at - interval '1 year' WHERE tenant_id = $1 AND subject_id = $2",
		s.TenantID, s.SubjectID)
}

func TestFR14_SummarizeOnlyAfterExtraction(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	other := store.Scope{TenantID: s.TenantID, SubjectID: "other"}
	m := &memoryModel{}
	w := q.consolidator(m)
	q.say(t, s, "done", march, "user: user|The user lives in Bogota", "assistant: Bogota is lovely")
	cleaned := q.say(t, s, "cleaned", march, "user: user|The user has a dog")
	failed := q.say(t, s, "failed", march, "user: user|The user plays chess")
	var yesterday time.Time
	if err := q.admin.QueryRow(t.Context(), "SELECT now() - interval '1 day'").Scan(&yesterday); err != nil {
		t.Fatal(err)
	}
	q.say(t, s, "recent", yesterday, "user: user|The user reads novels")
	w.drain(t)
	pending := q.say(t, other, "done", march, "user: user|Another user")
	q.asAdmin(t, "UPDATE jobs SET run_after = now() + interval '1 day' WHERE id = $1", pending)
	q.asAdmin(t, "DELETE FROM jobs WHERE id = $1", cleaned)
	q.asAdmin(t, "UPDATE jobs SET status = 'failed' WHERE id = $1", failed)
	q.retention(t, s, `{"episode_retention_days": 30}`)
	q.retention(t, other, `{"episode_retention_days": 30}`)
	q.say(t, s, "imported", march, "user: user|The user imported this")
	w.drain(t)

	job := q.consolidate(t, s)
	w.drain(t)
	if j := q.job(t, s, job); j.Status != "done" || string(j.Result) != `{"archived": 0, "summaries_queued": 2}` {
		t.Fatalf("consolidate job = %s %s, want done with two summaries queued", j.Status, j.Result)
	}
	done := q.episodes(t, s, "done")
	if len(done) != 1 || done[0].Role != "summary" || done[0].Seq != 2 || done[0].Content != "A summary of 2 messages" ||
		done[0].Trust != "assistant" || !done[0].OccurredAt.Equal(march) || !done[0].Embedded {
		t.Fatalf("session done = %+v; want one embedded summary of both messages at the last seq, 2, trusted as the assistant", done)
	}
	if got := q.episodes(t, s, "cleaned"); len(got) != 1 || got[0].Role != "summary" {
		t.Errorf("session cleaned = %+v; want its summary: a job the cleanup deleted counts as done", got)
	}
	for _, kept := range []string{"failed", "recent", "imported"} {
		if got := q.episodes(t, s, kept); len(got) != 1 || got[0].Role != "user" {
			t.Errorf("session %s = %+v; want it untouched", kept, got)
		}
	}
	if got := q.episodes(t, other, "done"); len(got) != 1 || got[0].Role != "user" {
		t.Errorf("other subject's session = %+v; want it untouched: its extraction is queued", got)
	}

	src := q.sourcesOf(t, s, "The user lives in Bogota")
	if len(src) != 1 || src[0].EpisodeID == nil || *src[0].EpisodeID != done[0].ID ||
		src[0].SessionID != "done" || src[0].Seq != 1 || src[0].Role != "user" || !src[0].OccurredAt.Equal(march) {
		t.Errorf("sources = %+v; want the summary's id with the original message's session, seq, role and date", src)
	}
	q.retention(t, s, `{"episode_retention_days": 30}`)
	q.asAdmin(t, "UPDATE jobs SET dedupe_key = '2000-01-01' WHERE id = $1", job)
	again := q.consolidate(t, s)
	w.drain(t)
	// Stored a year ago now, the imported session is old; the summaries are
	// not summarized again.
	if j := q.job(t, s, again); string(j.Result) != `{"archived": 0, "summaries_queued": 1}` {
		t.Errorf("next consolidation = %s; want the imported session's summary alone", j.Result)
	}
	if got := q.episodes(t, s, "imported"); len(got) != 1 || got[0].Role != "summary" {
		t.Errorf("session imported = %+v, want its summary", got)
	}
}

// A client that numbers its messages goes on after the summary; the seqs it
// replaced conflict.
func TestFR14_WriteAfterSummary(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	w := q.consolidator(&memoryModel{})
	q.say(t, s, "old", march, "user: user|The user lives in Bogota", "assistant: Bogota is lovely")
	w.drain(t)
	q.retention(t, s, `{"episode_retention_days": 30}`)
	q.consolidate(t, s)
	w.drain(t)
	msg := func(content string) []store.NewEpisode {
		return []store.NewEpisode{{Role: "user", Content: content, Trust: "user", OccurredAt: august, Embedding: unitVector()}}
	}
	for _, seq := range []int{1, 2} {
		_, err := store.WriteEpisodes(t.Context(), q.pool, s, store.Write{SessionID: "old", FirstSeq: seq, Episodes: msg("I live in Bogota")})
		if !errors.Is(err, store.ErrEpisodeConflict) {
			t.Errorf("write of seq %d after its summary: %v, want ErrEpisodeConflict", seq, err)
		}
	}
	if _, err := store.WriteEpisodes(t.Context(), q.pool, s, store.Write{SessionID: "old", FirstSeq: 3, Episodes: msg("I moved")}); err != nil {
		t.Errorf("write of seq 3, after the summary: %v", err)
	}
	if got := q.episodes(t, s, "old"); len(got) != 2 || got[0].Role != "summary" || got[1].Seq != 3 {
		t.Errorf("session = %+v, want the summary and seq 3", got)
	}
}

func TestFR14_UnsummarizedWithPendingExtraction(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	w := q.consolidator(&memoryModel{})
	pending := q.say(t, s, "old", march, "user: user|The user lives in Bogota")
	q.asAdmin(t, "UPDATE jobs SET run_after = now() + interval '1 day' WHERE id = $1", pending)
	q.retention(t, s, `{"episode_retention_days": 30}`)
	job := q.consolidate(t, s)
	w.drain(t)
	if j := q.job(t, s, job); string(j.Result) != `{"archived": 0, "summaries_queued": 0}` {
		t.Errorf("consolidate job result = %s, want no summary while the extraction is queued", j.Result)
	}
	if got := q.episodes(t, s, "old"); len(got) != 1 || got[0].Role != "user" {
		t.Errorf("session = %+v; want it untouched", got)
	}
}

func TestFR14_SessionChangedAfterQueueingKeepsEpisodes(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	m := &memoryModel{}
	w := q.consolidator(m)
	q.say(t, s, "old", march, "user: user|The user lives in Bogota")
	w.drain(t)
	q.retention(t, s, `{"episode_retention_days": 30}`)
	daily := q.consolidate(t, s)
	w.step(t, t.Context())
	if j := q.job(t, s, daily); string(j.Result) != `{"archived": 0, "summaries_queued": 1}` {
		t.Fatalf("daily job = %s, want one summary queued", j.Result)
	}
	q.say(t, s, "old", march, "user: user|The user has a dog")
	w.drain(t)
	var result string
	if err := q.admin.QueryRow(t.Context(), "SELECT result::text FROM jobs WHERE kind = 'consolidate' AND payload ? 'session_id'").Scan(&result); err != nil {
		t.Fatalf("read the summary job: %v", err)
	}
	if result != `{"summarized": 0}` {
		t.Errorf("summary job result = %s, want nothing summarized", result)
	}
	if got := q.episodes(t, s, "old"); len(got) != 2 || got[0].Role != "user" || got[1].Role != "user" {
		t.Errorf("session = %+v; want both messages: it changed after its summary was queued", got)
	}
	if len(m.summaries) != 0 {
		t.Errorf("%d summary calls, want none for a session that changed", len(m.summaries))
	}
	// On a later day the session, old again, gets a summary job of its own.
	q.retention(t, s, `{"episode_retention_days": 30}`)
	q.asAdmin(t, "UPDATE jobs SET dedupe_key = '2000-01-01' WHERE id = $1", daily)
	q.consolidate(t, s)
	w.drain(t)
	if got := q.episodes(t, s, "old"); len(got) != 1 || got[0].Role != "summary" {
		t.Errorf("session on a later day = %+v, want its summary", got)
	}
}

// While the summary is written, a write extends the session, or its
// extraction fails again: the summary is not stored.
func TestFR14_SessionChangedWhileSummarizing(t *testing.T) {
	for name, change := range map[string]func(q queue, s store.Scope, extraction [16]byte){
		// Stored without extraction, as by a process without a ChatModel.
		"new message": func(q queue, s store.Scope, _ [16]byte) {
			w := store.Write{SessionID: "old", Episodes: []store.NewEpisode{
				{Role: "user", Content: "I have a dog", Trust: "user", OccurredAt: march, Embedding: unitVector()},
			}}
			if _, err := store.WriteEpisodes(t.Context(), q.pool, s, w); err != nil {
				t.Errorf("WriteEpisodes: %v", err)
			}
		},
		"failed extraction": func(q queue, _ store.Scope, extraction [16]byte) {
			q.asAdmin(t, "UPDATE jobs SET status = 'failed' WHERE id = $1", extraction)
		},
	} {
		t.Run(name, func(t *testing.T) {
			q := newQueue(t)
			s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
			m := &memoryModel{}
			w := q.consolidator(m)
			extraction := q.say(t, s, "old", march, "user: user|The user lives in Bogota")
			w.drain(t)
			q.retention(t, s, `{"episode_retention_days": 30}`)
			m.summarizing = func() { change(q, s, extraction) }
			q.consolidate(t, s)
			w.step(t, t.Context())
			w.step(t, t.Context())
			var outcome string
			if err := q.admin.QueryRow(t.Context(), `SELECT status || ' ' || coalesce(result::text, '')
				FROM jobs WHERE kind = 'consolidate' AND payload ? 'session_id'`).Scan(&outcome); err != nil {
				t.Fatalf("read the summary job: %v", err)
			}
			if outcome != `done {"summarized": 0}` {
				t.Errorf("summary job = %s, want done without summarizing", outcome)
			}
			if len(m.summaries) != 1 {
				t.Fatalf("%d summary calls, want 1", len(m.summaries))
			}
			if got := q.episodes(t, s, "old"); len(got) == 0 || got[0].Role != "user" || got[len(got)-1].Role != "user" {
				t.Errorf("session = %+v; want its messages and no summary", got)
			}
		})
	}
}

func TestFR14_NoRetentionKeepsEpisodes(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	w := q.consolidator(&memoryModel{})
	q.say(t, s, "old", march, "user: user|The user lives in Bogota")
	w.drain(t)
	q.retention(t, s, `{"other_key": 1}`)
	job := q.consolidate(t, s)
	w.drain(t)
	if j := q.job(t, s, job); j.Status != "done" || string(j.Result) != `{"archived": 0, "summaries_queued": 0}` {
		t.Errorf("consolidate job = %s %s, want done without summaries", j.Status, j.Result)
	}
	if got := q.episodes(t, s, "old"); len(got) != 1 {
		t.Errorf("session = %+v; want its episode", got)
	}
}

func TestFR14_InvalidRetentionFails(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	w := q.consolidator(&memoryModel{})
	q.say(t, s, "old", march, "user: hello")
	w.drain(t)
	for _, policy := range []string{`{"episode_retention_days": 0}`, `{"episode_retention_days": 1.5}`, `{"episode_retention_days": "thirty"}`} {
		q.retention(t, s, policy)
		job := q.consolidate(t, s)
		w.drain(t)
		j := q.job(t, s, job)
		if j.Status != "queued" || j.Error == nil || *j.Error != "the subject's policy is not valid" {
			t.Errorf("with %s: job = %s, error %v; want a failed attempt that says the policy is not valid", policy, j.Status, deref(j.Error))
		}
		q.asAdmin(t, "DELETE FROM jobs WHERE id = $1", job)
	}
}

func TestFR14_ConsolidateTwiceSameDaySameJob(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "new-subject"}
	first, second := q.consolidate(t, s), q.consolidate(t, s)
	if first != second {
		t.Errorf("two consolidations on one day = %x and %x, want the same job", first, second)
	}
	if j := q.job(t, s, first); j.Kind != "consolidate" || j.Status != "queued" {
		t.Errorf("job = %s %s, want a queued consolidate job", j.Kind, j.Status)
	}
	q.asAdmin(t, "UPDATE jobs SET created_at = created_at - interval '1 day', dedupe_key = '2000-01-01' WHERE id = $1", first)
	if again := q.consolidate(t, s); again == first {
		t.Errorf("a consolidation on another day returned the old job")
	}
}

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

func TestFR14_QueuedSummaryNotQueuedAgain(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	w := q.consolidator(&memoryModel{})
	q.say(t, s, "old", march, "user: user|The user lives in Bogota")
	w.drain(t)
	q.retention(t, s, `{"episode_retention_days": 30}`)
	first := q.consolidate(t, s)
	w.step(t, t.Context())
	q.asAdmin(t, "UPDATE jobs SET run_after = now() + interval '1 day' WHERE kind = 'consolidate' AND payload ? 'session_id'")
	q.asAdmin(t, "UPDATE jobs SET dedupe_key = '2000-01-01' WHERE id = $1", first)
	second := q.consolidate(t, s)
	w.drain(t)
	if j := q.job(t, s, second); string(j.Result) != `{"archived": 0, "summaries_queued": 0}` {
		t.Errorf("second daily job = %s; want no summary while one of the session is queued", j.Result)
	}
}

// A fact stored before entities existed has no subject entity; it is not
// merged and does not stop the consolidation.
func TestFR13_FactWithoutEntitySkipped(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	w := q.consolidator(&memoryModel{})
	q.say(t, s, "s-1", march, "user: user|The user lives in Bogota")
	q.say(t, s, "s-2", august, "user: user|The user resides in Bogota")
	w.drain(t)
	q.asAdmin(t, "UPDATE facts SET subject_entity_id = NULL WHERE tenant_id = $1 AND statement = 'The user lives in Bogota'", s.TenantID)
	job := q.consolidate(t, s)
	w.drain(t)
	if j := q.job(t, s, job); j.Status != "done" || string(j.Result) != `{"archived": 0, "summaries_queued": 0}` {
		t.Errorf("consolidate job = %s %s, want done without archiving", j.Status, j.Result)
	}
}

func TestFR14_FailedSummaryWaitsForAChange(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	w := q.consolidator(&memoryModel{})
	q.say(t, s, "old", march, "user: user|The user lives in Bogota")
	w.drain(t)
	q.retention(t, s, `{"episode_retention_days": 30}`)
	first := q.consolidate(t, s)
	w.step(t, t.Context())
	q.asAdmin(t, "UPDATE jobs SET status = 'failed' WHERE kind = 'consolidate' AND payload ? 'session_id'")
	q.asAdmin(t, "UPDATE jobs SET dedupe_key = '2000-01-01' WHERE id = $1", first)
	second := q.consolidate(t, s)
	w.drain(t)
	if j := q.job(t, s, second); string(j.Result) != `{"archived": 0, "summaries_queued": 0}` {
		t.Errorf("daily job after a failed summary = %s; want none queued for the same episodes", j.Result)
	}
	q.say(t, s, "old", march, "user: user|The user has a dog")
	w.drain(t)
	q.retention(t, s, `{"episode_retention_days": 30}`)
	q.asAdmin(t, "UPDATE jobs SET dedupe_key = '2000-01-02' WHERE id = $1", second)
	third := q.consolidate(t, s)
	w.drain(t)
	if j := q.job(t, s, third); string(j.Result) != `{"archived": 0, "summaries_queued": 1}` {
		t.Errorf("daily job after the session changed = %s; want its summary queued", j.Result)
	}
	if got := q.episodes(t, s, "old"); len(got) != 1 || got[0].Role != "summary" {
		t.Errorf("session = %+v, want its summary", got)
	}
}
