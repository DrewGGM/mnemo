package mnemo

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/DrewGGM/mnemo/internal/extract"
	"github.com/DrewGGM/mnemo/internal/provider"
	"github.com/DrewGGM/mnemo/internal/store"
)

// Remember stores each message as an immutable episode with its embedding,
// numbered consecutively within its session. With WaitForExtraction it then
// extracts the facts of the episodes it stored with one extractor call and
// stores each as active; if that fails it returns the episodes and
// ErrExtraction.
//
// A write is idempotent two ways (FR-2). With WithIdempotencyKey, repeating
// the call with the same key and messages returns the episodes of the
// first call and stores nothing; other messages are ErrIdempotencyConflict.
// Messages with a Seq that the session already holds with the same role
// and content are returned as they are, and with another role or content
// are ErrEpisodeConflict. A repetition neither embeds nor extracts again.
func (s *Scope) Remember(ctx context.Context, msgs []Message, opts ...RememberOption) (RememberResult, error) {
	var o rememberOptions
	for _, opt := range opts {
		opt(&o)
	}
	if err := s.validateRemember(msgs, o); err != nil {
		return RememberResult{}, err
	}
	w := store.Write{SessionID: o.sessionID, FirstSeq: msgs[0].Seq, Episodes: newEpisodes(msgs), Key: o.idempotencyKey}
	if o.idempotencyKey != "" {
		w.RequestHash = requestHash(o.sessionID, msgs)
	}
	stored, replayed, err := store.FindWrite(ctx, s.m.pool, s.scope, w)
	if err != nil || replayed {
		return RememberResult{EpisodeIDs: stored}, err
	}
	if err := s.embedEpisodes(ctx, w.Episodes[len(stored):]); err != nil {
		return RememberResult{}, err
	}
	written, err := store.WriteEpisodes(ctx, s.m.pool, s.scope, w)
	if errors.Is(err, store.ErrSeqGap) {
		return RememberResult{}, fmt.Errorf("%w: messages[0].seq leaves a gap after the session's last episode", ErrInvalidInput)
	}
	if err != nil {
		return RememberResult{}, err
	}
	done, err := s.extractNew(ctx, o, written.New)
	return RememberResult{EpisodeIDs: written.IDs, ExtractionDone: done}, err
}

// embedEpisodes embeds the content of eps into them. The episodes before
// eps are stored already, so they need no embedding.
func (s *Scope) embedEpisodes(ctx context.Context, eps []store.NewEpisode) error {
	if len(eps) == 0 {
		return nil
	}
	texts := make([]string, len(eps))
	for i, e := range eps {
		texts[i] = e.Content
	}
	vecs, err := s.m.embed(ctx, texts)
	if err != nil {
		return err
	}
	for i := range eps {
		eps[i].Embedding = vecs[i]
	}
	return nil
}

// extractNew extracts the facts of ids, the episodes this call stored, if
// the call waits for it, and reports whether nothing of them is left to
// extract (see RememberResult.ExtractionDone).
func (s *Scope) extractNew(ctx context.Context, o rememberOptions, ids [][16]byte) (bool, error) {
	switch {
	case o.extractWait == 0 || len(ids) == 0:
		return false, nil
	case s.m.chat == nil:
		return true, nil
	}
	if err := s.extractFacts(ctx, o.sessionID, ids, o.extractWait); err != nil {
		return false, fmt.Errorf("%w: %w", ErrExtraction, err)
	}
	return true, nil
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

// extractFacts reads the batch ids with the messages before it, extracts
// their facts and stores them with their embeddings, all within wait.
func (s *Scope) extractFacts(ctx context.Context, sessionID string, ids [][16]byte, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	before, batch, err := store.ExtractionWindow(ctx, s.m.pool, s.scope, sessionID, ids, extractContext)
	if err != nil {
		return err
	}
	w := extract.Window{SessionDate: batch[0].OccurredAt, Context: extractMessages(before), New: extractMessages(batch)}
	cands, _, err := extract.Extract(ctx, extractChat{chat: s.m.chat}, w)
	if err != nil || len(cands) == 0 {
		return err
	}
	statements := make([]string, len(cands))
	for i, c := range cands {
		statements[i] = c.Statement
	}
	vecs, err := s.m.embed(ctx, statements)
	if err != nil {
		return err
	}
	bySeq := make(map[int]store.SessionEpisode, len(before)+len(batch))
	for _, e := range slices.Concat(before, batch) {
		bySeq[e.Seq] = e
	}
	facts := make([]store.NewFact, len(cands))
	for i, c := range cands {
		facts[i] = newFact(c, vecs[i], bySeq)
	}
	_, err = store.InsertFacts(ctx, s.m.pool, s.scope, facts)
	return err
}

// newFact keeps the object as a plain value, because linking it to an
// entity needs the entities table (T-017). The fact's trust is the least
// trusted role among its sources.
func newFact(c extract.Candidate, vec []float32, bySeq map[int]store.SessionEpisode) store.NewFact {
	f := store.NewFact{
		Predicate: c.Predicate, ObjectValue: c.Object, Statement: c.Statement,
		ValidFrom: c.ValidFrom, ValidTo: c.ValidTo, Trust: "user", Confidence: c.Confidence, Embedding: vec,
	}
	for _, seq := range c.SourceSeq {
		e := bySeq[seq]
		f.Sources = append(f.Sources, e.ID)
		if trust := trustOf(e.Role); trust == "untrusted" || trust == "assistant" && f.Trust == "user" {
			f.Trust = trust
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

// extractChat lets the extractor call a ChatModel with the request types of
// internal/provider: internal/extract cannot import this package, which
// imports it.
type extractChat struct{ chat ChatModel }

func (c extractChat) Complete(ctx context.Context, req provider.ChatRequest) (provider.ChatResponse, error) {
	resp, err := c.chat.Complete(ctx, ChatRequest(req))
	return provider.ChatResponse{Text: resp.Text, Usage: provider.Usage(resp.Usage)}, err
}
