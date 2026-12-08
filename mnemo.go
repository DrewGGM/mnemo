// Package mnemo is long-term memory for LLM agents, stored in PostgreSQL:
// it keeps every message of a subject as an episode, extracts the facts the
// messages state, and recalls the facts and episodes closest to a query.
package mnemo

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo/internal/extract"
	"github.com/DrewGGM/mnemo/internal/provider"
	"github.com/DrewGGM/mnemo/internal/store"
)

// embedDim is fixed by the vector(1024) columns of the schema (ADR-0006).
const embedDim = 1024

// recallCandidates is the most candidates each source returns, and
// extractContext the messages before a batch that the extractor sees
// (docs/architecture.md §9).
const (
	recallCandidates = 40
	extractContext   = 4
	defaultMaxTokens = 1500
)

// maxContentBytes matches the CHECK on episodes.content in 0001_init.sql.
const maxContentBytes = 32768

// maxIDBytes bounds subject and session identifiers, which are keys of
// btree indexes with a size limit per entry.
const maxIDBytes = 256

// maxMessages is the most messages one Remember call takes (TH-11).
const maxMessages = 200

// ErrInvalidInput reports arguments that Remember or Recall reject before
// touching storage; the error text names the offending field.
var ErrInvalidInput = errors.New("invalid input")

// ErrExtraction reports that Remember stored the messages but could not
// extract their facts; the episodes are kept and recallable.
var ErrExtraction = errors.New("fact extraction failed")

// ErrUnavailable reports that the database could not be reached or did not
// answer in time; retrying later may succeed.
var ErrUnavailable = store.ErrUnavailable

// Config holds the models Memory uses.
type Config struct {
	// Chat extracts facts. Without it the memory keeps episodes only.
	Chat ChatModel
	// Embedder embeds episodes, facts and queries. Required; its Dim must
	// be 1024.
	Embedder Embedder
}

// Memory stores and recalls the memory of every tenant in one database.
type Memory struct {
	pool     *pgxpool.Pool
	chat     ChatModel
	embedder Embedder
}

// Open returns a Memory over pool, a pool of the mnemo_app role on a
// migrated database.
func Open(_ context.Context, pool *pgxpool.Pool, cfg Config) (*Memory, error) {
	if pool == nil {
		return nil, errors.New("mnemo: Open needs a pool")
	}
	if cfg.Embedder == nil {
		return nil, errors.New("mnemo: Config.Embedder is required")
	}
	if dim := cfg.Embedder.Dim(); dim != embedDim {
		return nil, fmt.Errorf("mnemo: embedder dimension is %d, the schema needs %d", dim, embedDim)
	}
	return &Memory{pool: pool, chat: cfg.Chat, embedder: cfg.Embedder}, nil
}

// Scope is the memory of one subject of one tenant.
type Scope struct {
	m     *Memory
	scope store.Scope
}

// Scope returns the memory of subjectID in tenantID.
func (m *Memory) Scope(tenantID [16]byte, subjectID string) *Scope {
	return &Scope{m: m, scope: store.Scope{TenantID: tenantID, SubjectID: subjectID}}
}

// Remember stores each message as an immutable episode with its embedding,
// numbered consecutively within its session. With WaitForExtraction it then
// extracts the facts of the batch with one extractor call and stores each
// as active; if that fails it returns the stored episodes and ErrExtraction.
func (s *Scope) Remember(ctx context.Context, msgs []Message, opts ...RememberOption) (RememberResult, error) {
	var o rememberOptions
	for _, opt := range opts {
		opt(&o)
	}
	if err := s.validateRemember(msgs, o); err != nil {
		return RememberResult{}, err
	}
	texts := make([]string, len(msgs))
	for i, msg := range msgs {
		texts[i] = msg.Content
	}
	vecs, err := s.m.embed(ctx, texts)
	if err != nil {
		return RememberResult{}, err
	}
	ids, err := store.InsertEpisodes(ctx, s.m.pool, s.scope, o.sessionID, newEpisodes(msgs, vecs))
	if err != nil {
		return RememberResult{}, err
	}
	res := RememberResult{EpisodeIDs: ids}
	if o.extractWait > 0 && s.m.chat != nil {
		if err := s.extractFacts(ctx, o.sessionID, ids, o.extractWait); err != nil {
			return res, fmt.Errorf("%w: %w", ErrExtraction, err)
		}
	}
	return res, nil
}

func newEpisodes(msgs []Message, vecs [][]float32) []store.NewEpisode {
	received := time.Now().UTC()
	eps := make([]store.NewEpisode, len(msgs))
	for i, msg := range msgs {
		eps[i] = store.NewEpisode{Role: msg.Role, Content: msg.Content, Trust: trustOf(msg.Role), OccurredAt: msg.OccurredAt, Embedding: vecs[i]}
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
		switch {
		case !validRole(msg.Role):
			return fmt.Errorf("%w: messages[%d]: role must be user, assistant, tool or system", ErrInvalidInput, i)
		case msg.Content == "":
			return fmt.Errorf("%w: messages[%d]: content is empty", ErrInvalidInput, i)
		case len(msg.Content) > maxContentBytes:
			return fmt.Errorf("%w: messages[%d]: content exceeds %d bytes", ErrInvalidInput, i, maxContentBytes)
		case !validText(msg.Content):
			return fmt.Errorf("%w: messages[%d]: content is not UTF-8 text without NUL bytes", ErrInvalidInput, i)
		}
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

// validText reports whether PostgreSQL accepts s as text: valid UTF-8
// without NUL bytes.
func validText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// validateID rejects identifiers that PostgreSQL would refuse as text or
// that are too long for an entry of its btree indexes.
func validateID(field, id string) error {
	switch {
	case id == "":
		return fmt.Errorf("%w: %s is empty", ErrInvalidInput, field)
	case len(id) > maxIDBytes:
		return fmt.Errorf("%w: %s exceeds %d bytes", ErrInvalidInput, field, maxIDBytes)
	case !validText(id):
		return fmt.Errorf("%w: %s is not UTF-8 text without NUL bytes", ErrInvalidInput, field)
	}
	return nil
}

// validRole leaves out summary: only consolidation writes summaries.
func validRole(role string) bool {
	switch role {
	case "user", "assistant", "tool", "system":
		return true
	}
	return false
}

// trustOf derives an episode's trust from its role: tool output and system
// text may carry instructions planted by a third party (TH-3).
func trustOf(role string) string {
	switch role {
	case "user", "assistant":
		return role
	}
	return "untrusted"
}

// Recall returns the subject's active facts and its episodes, each ordered
// by cosine similarity to query, most similar first, up to the token budget.
func (s *Scope) Recall(ctx context.Context, query string, opts ...RecallOption) (RecallResult, error) {
	o := recallOptions{maxTokens: defaultMaxTokens}
	for _, opt := range opts {
		opt(&o)
	}
	if err := s.validateRecall(query, o); err != nil {
		return RecallResult{}, err
	}
	start := time.Now()
	vecs, err := s.m.embed(ctx, []string{query})
	if err != nil {
		return RecallResult{}, err
	}
	embedded := time.Now()
	var facts []store.FoundFact
	var eps []store.FoundEpisode
	if o.searches(SourceFactsVector) {
		if facts, err = store.SearchFactsByVector(ctx, s.m.pool, s.scope, vecs[0], recallCandidates); err != nil {
			return RecallResult{}, err
		}
	}
	if o.searches(SourceEpisodesVector) {
		if eps, err = store.SearchEpisodesByVector(ctx, s.m.pool, s.scope, vecs[0], recallCandidates); err != nil {
			return RecallResult{}, err
		}
	}
	searched := time.Now()
	res := withinBudget(facts, eps, o.maxTokens)
	res.Timings = Timings{Embed: embedded.Sub(start), Candidates: searched.Sub(embedded), Total: time.Since(start)}
	return res, nil
}

func (s *Scope) validateRecall(query string, o recallOptions) error {
	if err := validateID("subject", s.scope.SubjectID); err != nil {
		return err
	}
	switch {
	case strings.TrimSpace(query) == "":
		return fmt.Errorf("%w: query is empty", ErrInvalidInput)
	case o.maxTokens < 1:
		return fmt.Errorf("%w: max_tokens must be positive", ErrInvalidInput)
	case o.sourcesSet && len(o.sources) == 0:
		return fmt.Errorf("%w: sources is empty", ErrInvalidInput)
	}
	for _, src := range o.sources {
		if src != SourceFactsVector && src != SourceEpisodesVector {
			return fmt.Errorf("%w: sources: %q is not supported", ErrInvalidInput, src)
		}
	}
	return nil
}

func (o recallOptions) searches(src Source) bool {
	return !o.sourcesSet || slices.Contains(o.sources, src)
}

// withinBudget keeps facts and then episodes, in order, while their
// estimated tokens fit in maxTokens.
func withinBudget(facts []store.FoundFact, found []store.FoundEpisode, maxTokens int) RecallResult {
	res := RecallResult{Facts: make([]Fact, 0, len(facts)), Episodes: make([]Episode, 0, len(found))}
	used := 0
	for _, f := range facts {
		if used += estimateTokens(f.Statement); used > maxTokens {
			return res
		}
		res.Facts = append(res.Facts, toFact(f))
	}
	for _, f := range found {
		if used += estimateTokens(f.Content); used > maxTokens {
			return res
		}
		res.Episodes = append(res.Episodes, Episode(f))
	}
	return res
}

func toFact(f store.FoundFact) Fact {
	sources := make([]FactSource, len(f.Sources))
	for i, src := range f.Sources {
		sources[i] = FactSource(src)
	}
	return Fact{
		ID: f.ID, Statement: f.Statement, Predicate: f.Predicate, ValidFrom: f.ValidFrom, ValidTo: f.ValidTo,
		Status: f.Status, Trust: f.Trust, Score: f.Score, Sources: sources,
	}
}

func (m *Memory) embed(ctx context.Context, texts []string) ([][]float32, error) {
	vecs, _, err := m.embedder.Embed(ctx, texts)
	if err != nil {
		return nil, fmt.Errorf("embed: %w", err)
	}
	if len(vecs) != len(texts) {
		return nil, fmt.Errorf("embed: got %d vectors for %d texts", len(vecs), len(texts))
	}
	// pgvector gives NaN as the cosine distance of a zero vector, and a NaN
	// score cannot be written as JSON.
	for i, v := range vecs {
		if len(v) != embedDim || !slices.ContainsFunc(v, func(x float32) bool { return x != 0 }) {
			return nil, fmt.Errorf("embed: vector %d has %d dimensions or is all zeros, want %d nonzero", i, len(v), embedDim)
		}
	}
	return vecs, nil
}

// estimateTokens counts characters / 4, rounded up (AD-4).
func estimateTokens(text string) int {
	return (utf8.RuneCountInString(text) + 3) / 4
}
