package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo/internal/extract"
	"github.com/DrewGGM/mnemo/internal/store"
)

// extractContext is how many messages before a batch the extractor sees
// (docs/architecture.md §9).
const extractContext = 4

// Embed embeds texts, one vector per text in their order.
type Embed func(ctx context.Context, texts []string) ([][]float32, error)

// Extract returns the handler of extract jobs: it reads the batch of the
// job with the messages before it, extracts their facts with one extractor
// call and embeds them; its Commit stores each fact as active.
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
		return func(ctx context.Context, tx pgx.Tx) (any, error) {
			if _, err := store.InsertFacts(ctx, tx, s, facts); err != nil {
				return nil, err
			}
			return map[string]int{"facts": len(facts)}, nil
		}, nil
	}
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

// newFact keeps the object as a plain value, because linking it to an
// entity needs the entities table (T-017). The fact's trust is the least
// trusted one among its sources.
func newFact(c extract.Candidate, vec []float32, bySeq map[int]store.SessionEpisode) store.NewFact {
	f := store.NewFact{
		Predicate: c.Predicate, ObjectValue: c.Object, Statement: c.Statement,
		ValidFrom: c.ValidFrom, ValidTo: c.ValidTo, Trust: "user", Confidence: c.Confidence, Embedding: vec,
	}
	for _, seq := range c.SourceSeq {
		e := bySeq[seq]
		f.Sources = append(f.Sources, e.ID)
		if e.Trust == "untrusted" || e.Trust == "assistant" && f.Trust == "user" {
			f.Trust = e.Trust
		}
	}
	return f
}

func extractMessages(eps []store.SessionEpisode) []extract.Message {
	msgs := make([]extract.Message, len(eps))
	for i, e := range eps {
		msgs[i] = extract.Message{Seq: e.Seq, Role: e.Role, Content: e.Content, OccurredAt: e.OccurredAt}
	}
	return msgs
}
