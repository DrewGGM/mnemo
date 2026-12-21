package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Errors of FindWrite and WriteEpisodes that the request caused, not the
// database. The two conflicts wrap ErrConflict.
var (
	ErrConflict = errors.New("conflict")
	// ErrIdempotencyConflict reports an idempotency key of the subject that
	// a request with another body used in the last 24 hours.
	ErrIdempotencyConflict = fmt.Errorf("%w: idempotency key used with another request", ErrConflict)
	// ErrEpisodeConflict reports a (session_id, seq) that is stored with
	// another role or content, or that a summary replaced (T-026).
	ErrEpisodeConflict = fmt.Errorf("%w: episode stored with another role or content", ErrConflict)
	// ErrSeqGap reports a first seq beyond the one after the session's last
	// episode.
	ErrSeqGap = errors.New("seq leaves a gap in the session")
)

// errSeqHole reports stored seqs of a session that are not consecutive,
// which no write produces: only a summary (T-026) replaces the episodes
// before it, and storedPrefix refuses those seqs first.
var errSeqHole = errors.New("the stored seqs of the session have a gap")

// Write is a batch of messages of one session to store.
type Write struct {
	SessionID string
	// FirstSeq is the seq of the first episode, the rest following it; 0
	// numbers the batch after the session's last episode.
	FirstSeq int
	Episodes []NewEpisode
	// Key is the Idempotency-Key, or "" without one; RequestHash is the
	// SHA-256 of the request it came with.
	Key         string
	RequestHash [32]byte
	// Extract queues an extract job for the episodes the write stores.
	Extract bool
}

// Written identifies the episodes of a Write, in its order. New holds the
// ones this call stored; the others were stored by an earlier request. Job
// is the extract job of the episodes stored by this call or, for a request
// repeated with its Idempotency-Key, by the first one; nil if there is none.
type Written struct {
	IDs [][16]byte
	New [][16]byte
	Job *[16]byte
}

// A key lives 24 hours (docs/architecture.md §6); an older row is reused.
const replaySQL = `
SELECT request_hash, episode_ids, job_id FROM idempotency_keys
WHERE tenant_id = $1 AND subject_id = $2 AND key = $3 AND created_at > now() - interval '24 hours'`

const storedSQL = `
SELECT seq, id, role, content FROM episodes
WHERE tenant_id = $1 AND subject_id = $2 AND session_id = $3 AND seq BETWEEN $4 AND $5
ORDER BY seq`

// The last summary of a session replaced every episode before it.
const summarizedThroughSQL = `
SELECT coalesce(max(seq), 0) FROM episodes
WHERE tenant_id = $1 AND subject_id = $2 AND session_id = $3 AND role = 'summary'`

const rememberKeySQL = `
INSERT INTO idempotency_keys (tenant_id, subject_id, key, request_hash, episode_ids, job_id)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (tenant_id, subject_id, key)
DO UPDATE SET request_hash = excluded.request_hash, episode_ids = excluded.episode_ids,
              job_id = excluded.job_id, created_at = now()`

// FindWrite returns the episodes of w that earlier requests stored, without
// waiting for the subject's lock or storing anything, so that a repeated
// request needs no embedding: with replayed, those and the extract job of a
// request with w's key and request hash in the last 24 hours; otherwise the
// stored prefix of the batch by (session_id, seq), which WriteEpisodes
// checks again under the lock.
func FindWrite(ctx context.Context, pool *pgxpool.Pool, s Scope, w Write) (found Written, replayed bool, err error) {
	err = WithScope(ctx, pool, s, func(tx pgx.Tx) error {
		if w.Key != "" {
			if found, err = replay(ctx, tx, s, w); err != nil || found.IDs != nil {
				replayed = found.IDs != nil
				return err
			}
		}
		if w.FirstSeq > 0 {
			found.IDs, err = storedPrefix(ctx, tx, s, w, w.FirstSeq, w.FirstSeq+len(w.Episodes)-1)
		}
		return err
	})
	if err != nil {
		return Written{}, false, fmt.Errorf("find write: %w", err)
	}
	return found, replayed, nil
}

// WriteEpisodes stores the episodes of w that are not stored yet, in one
// transaction with the row of its idempotency key and the jobs they need,
// and creates the subject on its first write: with w.Extract an extract job
// for the new episodes, and an embed job if they have no embeddings. A key
// seen in the last 24 hours with the same request hash returns the episodes
// and job of that request and stores nothing. Episodes are matched by
// (session_id, seq): one stored with the same role and content is returned
// as it is.
func WriteEpisodes(ctx context.Context, pool *pgxpool.Pool, s Scope, w Write) (Written, error) {
	var out Written
	err := WithScope(ctx, pool, s, func(tx pgx.Tx) error {
		// The subject's lock makes a concurrent request with the same key
		// wait here, and then find this one's row.
		last, err := lockSubject(ctx, tx, s, w.SessionID)
		if err != nil {
			return err
		}
		if w.Key != "" {
			if out, err = replay(ctx, tx, s, w); err != nil || out.IDs != nil {
				return err
			}
		}
		if out, err = writeNew(ctx, tx, s, w, last); err != nil {
			return err
		}
		if out.Job, err = enqueueBatch(ctx, tx, s, w, last, out.New); err != nil || w.Key == "" {
			return err
		}
		_, err = tx.Exec(ctx, rememberKeySQL, s.TenantID, s.SubjectID, w.Key, w.RequestHash[:], out.IDs, out.Job)
		return err
	})
	if err != nil {
		return Written{}, fmt.Errorf("write episodes: %w", err)
	}
	return out, nil
}

// replay returns the episodes and extract job of an earlier request with
// w's key, no episodes if there is none, or ErrIdempotencyConflict if its
// body was another.
func replay(ctx context.Context, tx pgx.Tx, s Scope, w Write) (Written, error) {
	var hash []byte
	var out Written
	err := tx.QueryRow(ctx, replaySQL, s.TenantID, s.SubjectID, w.Key).Scan(&hash, &out.IDs, &out.Job)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Written{}, nil
	case err != nil:
		return Written{}, err
	case string(hash) != string(w.RequestHash[:]):
		return Written{}, ErrIdempotencyConflict
	}
	return out, nil
}

// enqueueBatch queues the jobs of the episodes ids, which the write stored
// in its session after seq last, and returns the extract job if it queued
// one. The dedupe key names the session and the seqs of the batch.
func enqueueBatch(ctx context.Context, tx pgx.Tx, s Scope, w Write, last int, ids [][16]byte) (*[16]byte, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	key := fmt.Sprintf("%s:%d-%d", w.SessionID, last+1, last+len(ids))
	batch := Batch{SessionID: w.SessionID, EpisodeIDs: make([]pgtype.UUID, len(ids))}
	for i, id := range ids {
		batch.EpisodeIDs[i] = pgtype.UUID{Bytes: id, Valid: true}
	}
	// The episodes the write stores are embedded together or not at all.
	if w.Episodes[len(w.Episodes)-1].Embedding == nil {
		if _, err := EnqueueJob(ctx, tx, s.SubjectID, "embed", key, batch); err != nil {
			return nil, err
		}
	}
	if !w.Extract {
		return nil, nil
	}
	job, err := EnqueueJob(ctx, tx, s.SubjectID, "extract", key, batch)
	return &job, err
}

// writeNew returns the episodes of w that the session already holds, after
// checking that they match, and inserts the rest after last, the session's
// last seq.
func writeNew(ctx context.Context, tx pgx.Tx, s Scope, w Write, last int) (Written, error) {
	first := w.FirstSeq
	if first == 0 {
		first = last + 1
	}
	if first > last+1 {
		return Written{}, ErrSeqGap
	}
	var out Written
	// Seqs run from 1 without gaps in a session after its last summary, so
	// the stored episodes of the batch are a prefix of it and the rest
	// starts right after last.
	if first <= last {
		upto := min(last, first+len(w.Episodes)-1)
		ids, err := storedPrefix(ctx, tx, s, w, first, upto)
		if err == nil && len(ids) != upto-first+1 {
			err = errSeqHole
		}
		if err != nil || len(ids) == len(w.Episodes) {
			return Written{IDs: ids}, err
		}
		out.IDs = ids
	}
	var err error
	out.New, err = insertEpisodes(ctx, tx, s, w.SessionID, last, w.Episodes[len(out.IDs):])
	out.IDs = append(out.IDs, out.New...)
	return out, err
}

// storedPrefix returns the stored episodes of w from seq first to upto, which
// must be consecutive from first and match w in role and content; a first
// seq that a summary replaced conflicts.
func storedPrefix(ctx context.Context, tx pgx.Tx, s Scope, w Write, first, upto int) ([][16]byte, error) {
	var through int
	if err := tx.QueryRow(ctx, summarizedThroughSQL, s.TenantID, s.SubjectID, w.SessionID).Scan(&through); err != nil {
		return nil, err
	}
	if first <= through {
		return nil, fmt.Errorf("%w: seq %d is summarized", ErrEpisodeConflict, first)
	}
	rows, err := tx.Query(ctx, storedSQL, s.TenantID, s.SubjectID, w.SessionID, first, upto)
	if err != nil {
		return nil, err
	}
	var ids [][16]byte
	var seq int
	var id [16]byte
	var role, content string
	_, err = pgx.ForEachRow(rows, []any{&seq, &id, &role, &content}, func() error {
		if seq != first+len(ids) {
			return errSeqHole
		}
		if e := w.Episodes[seq-first]; e.Role != role || e.Content != content {
			return fmt.Errorf("%w: seq %d", ErrEpisodeConflict, seq)
		}
		ids = append(ids, id)
		return nil
	})
	return ids, err
}
