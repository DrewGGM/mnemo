package mnemo

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/DrewGGM/mnemo/internal/store"
)

// Remember stores each message as an immutable episode with its embedding,
// numbered consecutively within its session, and with a ChatModel queues
// the extraction of their facts in the same transaction (ADR-0005); the
// worker (RunWorker) runs it. If the embedder fails, the episodes are
// stored without embeddings and an embed job adds them later. With
// WaitForExtraction, Remember then waits for the extraction job: if it
// fails for good, Remember returns the episodes and ErrExtraction.
//
// A write is idempotent two ways (FR-2). With WithIdempotencyKey, repeating
// the call with the same key and messages returns the episodes and the
// extraction job of the first call and stores nothing; other messages are
// ErrIdempotencyConflict. Messages with a Seq that the session already
// holds with the same role and content are returned as they are, and with
// another role or content are ErrEpisodeConflict. A repetition neither
// embeds nor queues anything again.
func (s *Scope) Remember(ctx context.Context, msgs []Message, opts ...RememberOption) (RememberResult, error) {
	var o rememberOptions
	for _, opt := range opts {
		opt(&o)
	}
	if err := s.validateRemember(msgs, o); err != nil {
		return RememberResult{}, err
	}
	w := store.Write{SessionID: o.sessionID, FirstSeq: msgs[0].Seq, Episodes: newEpisodes(msgs), Key: o.idempotencyKey, Extract: s.m.chat != nil}
	if o.idempotencyKey != "" {
		w.RequestHash = requestHash(o.sessionID, msgs)
	}
	found, replayed, err := store.FindWrite(ctx, s.m.pool, s.scope, w)
	if err != nil {
		return RememberResult{}, err
	}
	if replayed {
		return s.waitForExtraction(ctx, o, RememberResult{EpisodeIDs: found.IDs, JobID: found.Job})
	}
	s.embedEpisodes(ctx, w.Episodes[len(found.IDs):])
	written, err := store.WriteEpisodes(ctx, s.m.pool, s.scope, w)
	if errors.Is(err, store.ErrSeqGap) {
		return RememberResult{}, fmt.Errorf("%w: messages[0].seq leaves a gap after the session's last episode", ErrInvalidInput)
	}
	if err != nil {
		return RememberResult{}, err
	}
	res := RememberResult{EpisodeIDs: written.IDs, JobID: written.Job}
	if len(written.New) == 0 {
		// A concurrent request with the same key stored them first.
		return s.waitForExtraction(ctx, o, res)
	}
	s.m.queued.broadcast()
	return s.extraction(ctx, o, res)
}

// extraction reports on the extraction of the episodes that a call stored:
// there is none without a ChatModel, it waits for the next day when the
// tenant spent its daily extraction tokens, or Remember waits for it.
func (s *Scope) extraction(ctx context.Context, o rememberOptions, res RememberResult) (RememberResult, error) {
	switch {
	case s.m.chat == nil:
		res.ExtractionDone = o.extractWait > 0
		return res, nil
	case s.overQuota(ctx):
		res.ExtractionPostponed = true
		return res, nil
	}
	return s.waitForExtraction(ctx, o, res)
}

// overQuota reports whether the tenant spent its daily extraction tokens. A
// failure to read them is logged and taken as not over: the worker checks
// again before it extracts.
func (s *Scope) overQuota(ctx context.Context) bool {
	_, over, err := s.m.overQuota(ctx, s.scope.TenantID)
	if err != nil {
		s.m.logger.Warn("read the daily extraction tokens of the tenant", "error", err)
	}
	return over
}

// embedEpisodes embeds the content of eps into them. The episodes before
// eps are stored already, so they need no embedding. If the embedder fails,
// eps keep no embedding, and WriteEpisodes queues an embed job for them.
func (s *Scope) embedEpisodes(ctx context.Context, eps []store.NewEpisode) {
	if len(eps) == 0 {
		return
	}
	texts := make([]string, len(eps))
	for i, e := range eps {
		texts[i] = e.Content
	}
	vecs, err := s.m.embed(ctx, call{scope: s.scope, op: "remember"}, texts)
	if err != nil {
		s.m.logger.Warn("embedding failed: storing the episodes without embeddings and queueing their embedding", "error", err)
		return
	}
	for i := range eps {
		eps[i].Embedding = vecs[i]
	}
}

// waitForExtraction waits, with WaitForExtraction, for the extraction job of
// res, and reports in res whether it is done.
func (s *Scope) waitForExtraction(ctx context.Context, o rememberOptions, res RememberResult) (RememberResult, error) {
	if o.extractWait == 0 || res.JobID == nil {
		return res, nil
	}
	job, ended := s.m.waitForJob(ctx, s.scope, *res.JobID, o.extractWait)
	switch {
	case !ended:
		return res, nil
	case job.Status == "done":
		res.ExtractionDone = true
		return res, nil
	}
	return res, fmt.Errorf("%w: the job is %s: %s", ErrExtraction, job.Status, job.Error)
}

// requestHash is the SHA-256 of a canonical encoding of the request: the
// same session and messages give the same hash whatever the order of the
// keys of a JSON body or the zone its times were written in.
func requestHash(sessionID string, msgs []Message) [32]byte {
	type message struct {
		Role, Content, OccurredAt string
		Seq                       int
	}
	req := struct {
		SessionID string
		Messages  []message
	}{SessionID: sessionID, Messages: make([]message, len(msgs))}
	for i, m := range msgs {
		req.Messages[i] = message{Role: m.Role, Content: m.Content, OccurredAt: m.OccurredAt.UTC().Format(time.RFC3339Nano), Seq: m.Seq}
	}
	b, _ := json.Marshal(req) // strings and ints always encode
	return sha256.Sum256(b)
}

// newEpisodes returns the episodes of msgs, without their embeddings.
func newEpisodes(msgs []Message) []store.NewEpisode {
	received := time.Now().UTC()
	eps := make([]store.NewEpisode, len(msgs))
	for i, msg := range msgs {
		eps[i] = store.NewEpisode{Role: msg.Role, Content: msg.Content, Trust: trustOf(msg.Role), OccurredAt: msg.OccurredAt}
		if msg.OccurredAt.IsZero() {
			eps[i].OccurredAt = received
		}
	}
	return eps
}

func (s *Scope) validateRemember(msgs []Message, o rememberOptions) error {
	if err := validateID("subject", s.scope.SubjectID); err != nil {
		return err
	}
	if !validText(o.sessionID) || len(o.sessionID) > maxIDBytes {
		return fmt.Errorf("%w: session_id must be UTF-8 text of at most %d bytes without NUL bytes", ErrInvalidInput, maxIDBytes)
	}
	if o.idempotencyKey != "" {
		if err := validateID("idempotency key", o.idempotencyKey); err != nil {
			return err
		}
	}
	if o.extractWait < 0 {
		return fmt.Errorf("%w: the extraction wait is negative", ErrInvalidInput)
	}
	return validateMessages(msgs)
}

func validateMessages(msgs []Message) error {
	switch {
	case len(msgs) == 0:
		return fmt.Errorf("%w: no messages", ErrInvalidInput)
	case len(msgs) > maxMessages:
		return fmt.Errorf("%w: more than %d messages", ErrInvalidInput, maxMessages)
	}
	for i, msg := range msgs {
		if err := validateMessage(msg); err != nil {
			return fmt.Errorf("%w: messages[%d]: %w", ErrInvalidInput, i, err)
		}
		// Either no message has a seq or each has the one after the last.
		want := 0
		if msgs[0].Seq != 0 {
			want = msgs[0].Seq + i
		}
		if msg.Seq != want {
			return fmt.Errorf("%w: messages[%d]: seq must be absent in every message or follow messages[0].seq", ErrInvalidInput, i)
		}
	}
	return nil
}

func validateMessage(msg Message) error {
	switch {
	case !validRole(msg.Role):
		return errors.New("role must be user, assistant, tool or system")
	case msg.Content == "":
		return errors.New("content is empty")
	case len(msg.Content) > maxContentBytes:
		return fmt.Errorf("content exceeds %d bytes", maxContentBytes)
	case !validText(msg.Content):
		return errors.New("content is not UTF-8 text without NUL bytes")
	case msg.Seq < 0:
		return errors.New("seq is negative")
	case msg.Seq > math.MaxInt32:
		return fmt.Errorf("seq exceeds %d", math.MaxInt32) // episodes.seq is int4
	}
	return nil
}
