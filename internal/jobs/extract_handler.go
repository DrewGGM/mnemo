package jobs

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo/internal/extract"
	"github.com/DrewGGM/mnemo/internal/resolve"
	"github.com/DrewGGM/mnemo/internal/store"
)

// extractContext is how many messages before a batch the extractor sees
// (docs/architecture.md §9).
const extractContext = 4

// neighbourLimit bounds the stored facts with a candidate's subject entity
// and predicate that its verdict sees, besides the nearest by vector.
const neighbourLimit = 10

// Embed embeds texts, one vector per text in their order.
type Embed func(ctx context.Context, texts []string) ([][]float32, error)

// Extract returns the handler of extract jobs: it reads the batch of the
// job with the messages before it, extracts their facts with one extractor
// call, embeds them and asks for a verdict on those that have stored
// neighbours (extract.Verdicts). Its Commit places each candidate among the
// stored facts with resolve.Plan and applies the transitions, one Commit
// of the subject at a time. If the neighbours changed since the verdict, as
// when another process's job superseded one or stored a new one, the job
// goes back to the queue without spending its attempt and runs again on the
// new state. Within a process, Worker runs one extraction of a subject at a
// time, so the neighbours change under a job only by another process's
// extraction or by a consolidate or forget job that archives one.
func Extract(pool *pgxpool.Pool, chat extract.ChatModel, embed Embed) Handler {
	return func(ctx context.Context, job store.Job) (Commit, error) {
		batch, err := readBatch(job)
		if err != nil {
			return nil, err
		}
		s := job.Scope()
		before, eps, err := store.ExtractionWindow(ctx, pool, s, batch.SessionID, batchIDs(batch), extractContext)
		if err != nil {
			return nil, stageFailed("reading the episodes failed", err)
		}
		w := extract.Window{SessionDate: eps[0].OccurredAt, Context: extractMessages(before), New: extractMessages(eps)}
		cands, _, err := extract.Extract(ctx, chat, w)
		if err != nil {
			return nil, stageFailed("the extraction failed", err)
		}
		facts, err := embedFacts(ctx, embed, cands, slices.Concat(before, eps))
		if err != nil {
			return nil, stageFailed("embedding the facts failed", err)
		}
		neighbours, err := findNeighbours(ctx, pool, s, facts)
		if err != nil {
			return nil, stageFailed("reading the stored facts failed", err)
		}
		verdicts, _, err := extract.Verdicts(ctx, chat, cands, forVerdicts(neighbours))
		if err != nil {
			return nil, stageFailed("the verdict failed", err)
		}
		r := resolution{scope: s, facts: facts, ids: newIDs(len(facts)), verdicts: verdicts, neighbours: neighbours}
		return r.commit, nil
	}
}

// staleReason is the job's error while it waits to run again on facts that
// changed under it.
const staleReason = "the stored facts changed while the batch was resolved; it runs again"

// resolution is what a job decided about its facts outside the transaction:
// the identifiers of the new facts, the verdicts, and the neighbours the
// verdicts saw.
type resolution struct {
	scope      store.Scope
	facts      []store.NewFact
	ids        [][16]byte
	verdicts   map[int]resolve.Verdict
	neighbours map[int][]store.Neighbour
}

func (r resolution) commit(ctx context.Context, tx pgx.Tx) (any, error) {
	if err := store.LockSubject(ctx, tx, r.scope); err != nil {
		return nil, err
	}
	again, err := neighboursIn(ctx, tx, r.scope, r.facts)
	if err != nil {
		return nil, err
	}
	if !sameNeighbours(r.neighbours, again) {
		return nil, Postpone(0, staleReason)
	}
	current := slices.Collect(maps.Values(neighbourFacts(again)))
	now := time.Now()
	content := make(map[[16]byte]store.NewFact, len(r.facts))
	var ts []resolve.Transition
	inserted := 0
	for i, f := range r.facts {
		c := resolve.Candidate{ID: r.ids[i], Trust: resolve.Trust(f.Trust), ValidFrom: f.ValidFrom, ValidTo: f.ValidTo}
		var v resolve.Verdict
		v, current, err = revive(ctx, tx, r.scope, f, r.verdicts[i], current)
		if err != nil {
			return nil, err
		}
		planned, err := plan(c, current, v, now)
		if err != nil {
			return nil, err
		}
		current = advance(current, planned)
		content[c.ID] = f
		for _, t := range planned {
			if t.NewFact != nil {
				inserted++
			}
		}
		ts = append(ts, planned...)
	}
	if err := store.ApplyTransitions(ctx, tx, r.scope, ts, content); err != nil {
		return nil, err
	}
	return map[string]int{"facts": inserted}, nil
}

// revive turns the add verdict of a candidate that says again a fact that
// decay archived into a duplicate of it, which brings it back (FR-15), and
// adds the fact to current. A candidate that replaces or repeats an active
// fact leaves the archived one as it is, and so does any other verdict:
// the verdict's model never sees archived facts.
func revive(ctx context.Context, tx pgx.Tx, s store.Scope, f store.NewFact, v resolve.Verdict, current []resolve.Fact) (resolve.Verdict, []resolve.Fact, error) {
	if v.Kind != resolve.VerdictAdd {
		return v, current, nil
	}
	decayed, err := store.Decayed(ctx, tx, s, store.NeighbourQuery{Subject: f.Subject, Predicate: f.Predicate})
	if err != nil {
		return v, current, err
	}
	same, ok := extract.SameStatement(f.Statement, forVerdict(decayed))
	if !ok {
		return v, current, nil
	}
	if !slices.ContainsFunc(current, func(c resolve.Fact) bool { return c.ID == same }) {
		i := slices.IndexFunc(decayed, func(n store.Neighbour) bool { return n.ID == same })
		current = append(current, decayed[i].Fact)
	}
	return resolve.Verdict{Kind: resolve.VerdictDuplicate, Targets: [][16]byte{same}}, current, nil
}

// plan is resolve.Plan, except for a verdict that Plan refuses
// (ErrInvalidVerdict), as when an earlier candidate of the batch superseded
// its target: a refused supersede adds the candidate, and a refused
// duplicate drops it, rather than storing again what is no longer true.
func plan(c resolve.Candidate, current []resolve.Fact, v resolve.Verdict, now time.Time) ([]resolve.Transition, error) {
	ts, err := resolve.Plan(c, current, v, now)
	switch {
	case err == nil || !errors.Is(err, resolve.ErrInvalidVerdict):
		return ts, err
	case v.Kind == resolve.VerdictSupersede:
		return resolve.Plan(c, current, resolve.Verdict{Kind: resolve.VerdictAdd}, now)
	}
	return nil, nil
}

// advance returns facts after ts, so that the next candidate of the batch
// is planned against the state this one leaves.
func advance(facts []resolve.Fact, ts []resolve.Transition) []resolve.Fact {
	for _, t := range ts {
		if t.NewFact != nil {
			facts = append(facts, *t.NewFact)
			continue
		}
		i := slices.IndexFunc(facts, func(f resolve.Fact) bool { return f.ID == t.FactID })
		switch t.Kind {
		case resolve.TransitionSupersede:
			facts[i].Status, facts[i].ValidTo, facts[i].SupersededBy = resolve.StatusSuperseded, t.ValidTo, t.SupersededBy
		case resolve.TransitionConfirm:
			facts[i].Status = resolve.StatusActive
		}
	}
	return facts
}

// findNeighbours returns the stored neighbours of each fact, by its index.
func findNeighbours(ctx context.Context, pool *pgxpool.Pool, s store.Scope, facts []store.NewFact) (out map[int][]store.Neighbour, err error) {
	err = store.WithScope(ctx, pool, s, func(tx pgx.Tx) error {
		out, err = neighboursIn(ctx, tx, s, facts)
		return err
	})
	return out, err
}

func neighboursIn(ctx context.Context, tx pgx.Tx, s store.Scope, facts []store.NewFact) (map[int][]store.Neighbour, error) {
	out := make(map[int][]store.Neighbour, len(facts))
	for i, f := range facts {
		ns, err := store.FindNeighbours(ctx, tx, s, store.NeighbourQuery{Subject: f.Subject, Predicate: f.Predicate, Embedding: f.Embedding}, neighbourLimit)
		if err != nil {
			return nil, err
		}
		out[i] = ns
	}
	return out, nil
}

// sameNeighbours reports whether every fact has the same neighbours, in the
// same order, in a and b. Only active facts are neighbours, and nothing
// changes an active fact's state without it ceasing to be active.
func sameNeighbours(a, b map[int][]store.Neighbour) bool {
	for i, ns := range a {
		if !slices.EqualFunc(ns, b[i], func(x, y store.Neighbour) bool { return x.ID == y.ID }) {
			return false
		}
	}
	return len(a) == len(b)
}

// neighbourFacts returns the neighbours of every fact once, by identifier.
func neighbourFacts(neighbours map[int][]store.Neighbour) map[[16]byte]resolve.Fact {
	out := map[[16]byte]resolve.Fact{}
	for _, ns := range neighbours {
		for _, n := range ns {
			out[n.ID] = n.Fact
		}
	}
	return out
}

func forVerdicts(neighbours map[int][]store.Neighbour) map[int][]extract.Neighbour {
	out := make(map[int][]extract.Neighbour, len(neighbours))
	for i, ns := range neighbours {
		out[i] = forVerdict(ns)
	}
	return out
}

func forVerdict(ns []store.Neighbour) []extract.Neighbour {
	var out []extract.Neighbour
	for _, n := range ns {
		out = append(out, extract.Neighbour{ID: n.ID, Statement: n.Statement, ValidFrom: n.ValidFrom, ValidTo: n.ValidTo})
	}
	return out
}

// newIDs returns n random version 4 UUIDs, the identifiers of the facts a
// job may insert: resolve.Plan needs them before anything is stored.
func newIDs(n int) [][16]byte {
	ids := make([][16]byte, n)
	for i := range ids {
		_, _ = rand.Read(ids[i][:]) // crypto/rand.Read never returns an error
		ids[i][6] = ids[i][6]&0x0f | 0x40
		ids[i][8] = ids[i][8]&0x3f | 0x80
	}
	return ids
}

func readBatch(job store.Job) (store.Batch, error) {
	var b store.Batch
	err := json.Unmarshal(job.Payload, &b)
	if err == nil && len(b.EpisodeIDs) == 0 {
		err = errors.New("no episodes")
	}
	if err != nil {
		return b, stageFailed("the job's payload is not valid", err)
	}
	return b, nil
}

func batchIDs(b store.Batch) [][16]byte {
	ids := make([][16]byte, len(b.EpisodeIDs))
	for i, id := range b.EpisodeIDs {
		ids[i] = id.Bytes
	}
	return ids
}

// embedFacts returns the facts of cands with their embeddings; eps are the
// episodes of the window, which their sources name by seq.
func embedFacts(ctx context.Context, embed Embed, cands []extract.Candidate, eps []store.SessionEpisode) ([]store.NewFact, error) {
	if len(cands) == 0 {
		return nil, nil
	}
	statements := make([]string, len(cands))
	for i, c := range cands {
		statements[i] = c.Statement
	}
	vecs, err := embed(ctx, statements)
	if err != nil {
		return nil, err
	}
	bySeq := make(map[int]store.SessionEpisode, len(eps))
	for _, e := range eps {
		bySeq[e.Seq] = e
	}
	facts := make([]store.NewFact, len(cands))
	for i, c := range cands {
		facts[i] = newFact(c, vecs[i], bySeq)
	}
	return facts, nil
}

// newFact is the fact of c, whose trust is the least trusted one among its
// sources.
func newFact(c extract.Candidate, vec []float32, bySeq map[int]store.SessionEpisode) store.NewFact {
	f := store.NewFact{
		Subject: c.Subject, Predicate: c.Predicate, Object: c.Object, ObjectIsEntity: c.ObjectIsEntity, Statement: c.Statement,
		ValidFrom: c.ValidFrom, ValidTo: c.ValidTo, Trust: "user", Confidence: c.Confidence, Embedding: vec,
	}
	for _, seq := range c.SourceSeq {
		e := bySeq[seq]
		f.Sources = append(f.Sources, e.ID)
		f.Trust = lowerTrust(f.Trust, e.Trust)
	}
	return f
}

// lowerTrust is the less trusted of a and b: user above assistant above
// untrusted.
func lowerTrust(a, b string) string {
	switch {
	case a == "untrusted" || b == "untrusted":
		return "untrusted"
	case a == "assistant" || b == "assistant":
		return "assistant"
	}
	return "user"
}

func extractMessages(eps []store.SessionEpisode) []extract.Message {
	msgs := make([]extract.Message, len(eps))
	for i, e := range eps {
		msgs[i] = extract.Message{Seq: e.Seq, Role: e.Role, Content: e.Content, OccurredAt: e.OccurredAt}
	}
	return msgs
}
