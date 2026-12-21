package mnemo

import "time"

// Message is one turn of a conversation to remember.
type Message struct {
	// Role is user, assistant, tool or system.
	Role    string
	Content string
	// OccurredAt is when the message was said, not when it is stored. If it
	// is zero, Remember uses the time it receives the message.
	OccurredAt time.Time
	// Seq numbers the message in its session, from 1 without gaps, so that
	// sending it again returns the stored episode. Zero numbers it after
	// the session's last episode. In one call either no message has a seq
	// or each has the one after the previous message's.
	Seq int
}

// RememberResult identifies the episodes of the messages of a Remember
// call, in their order, whether this call or an earlier one stored them.
type RememberResult struct {
	EpisodeIDs [][16]byte
	// JobID is the extraction job of the episodes this call stored or, for
	// a call repeated with its idempotency key, of those the first stored;
	// nil if none was queued.
	JobID *[16]byte
	// ExtractionDone reports, with WaitForExtraction, that the extraction is
	// over: the job of JobID is done, or this call stored episodes and there
	// is no ChatModel to extract them with.
	ExtractionDone bool
	// ExtractionPostponed reports that the tenant spent its daily extraction
	// tokens: the job of JobID waits for the next UTC day, and Remember does
	// not wait for it.
	ExtractionPostponed bool
}

// Episode is a stored message returned by Recall.
type Episode struct {
	ID         [16]byte
	SessionID  string
	Seq        int
	Role       string
	Content    string
	OccurredAt time.Time
	// Score is the cosine similarity between the episode and the query.
	Score float64
}

// Fact is a stored fact.
type Fact struct {
	ID        [16]byte
	Statement string
	Predicate string
	// ValidFrom and ValidTo bound when the fact is true in the world; nil
	// is an open end.
	ValidFrom *time.Time
	ValidTo   *time.Time
	// Status is active, superseded, retracted, archived or quarantined.
	Status string
	// Trust is user, assistant or untrusted: the least trusted role among
	// its sources.
	Trust string
	// Score is the cosine similarity between the fact and the query, and
	// zero outside Recall.
	Score   float64
	Sources []FactSource
	// Chain is the other facts of its chain, ordered by validity; only
	// Memory.Fact fills it.
	Chain []Fact
}

// FactFilter selects the facts that Scope.Facts lists. The zero value of a
// field does not filter.
type FactFilter struct {
	// Status is one of the statuses of Fact.
	Status string
	// Entity is the name of the subject entity of the facts.
	Entity string
	// AsOf keeps the facts valid at that instant.
	AsOf *time.Time
	// Cursor is the NextCursor of the previous page.
	Cursor string
	// Limit is the most facts of the page: 50 if zero, at most 200.
	Limit int
}

// FactPage is a page of facts in identifier order. NextCursor is empty on
// the last page.
type FactPage struct {
	Facts      []Fact
	NextCursor string
}

// FactSource is a message a fact comes from. EpisodeID is nil if the
// episode no longer exists; the rest is kept from when the fact was stored.
type FactSource struct {
	EpisodeID  *[16]byte
	SessionID  string
	Seq        int
	OccurredAt time.Time
	Role       string
}

// RecallResult holds the facts and the episodes of the subject closest to
// the query, most similar first, what Recall consumed and how long each
// stage took.
type RecallResult struct {
	Facts    []Fact
	Episodes []Episode
	Usage    RecallUsage
	Timings  Timings
}

// RecallUsage is the tokens that the model calls of Recall consumed.
type RecallUsage struct {
	EmbeddingTokens int
}

// Timings is the duration of each stage of Recall: embedding the query,
// searching the candidates and assembling the result within the budget.
type Timings struct {
	Embed      time.Duration
	Candidates time.Duration
	Assemble   time.Duration
	Total      time.Duration
}

// RememberOption changes how Remember stores messages.
type RememberOption func(*rememberOptions)

type rememberOptions struct {
	sessionID      string
	idempotencyKey string
	extractWait    time.Duration
}

// WithSession stores the messages in session id. Sequence numbers are
// consecutive within a session; without this option the session is "".
func WithSession(id string) RememberOption {
	return func(o *rememberOptions) { o.sessionID = id }
}

// WithIdempotencyKey makes a call repeated within 24 hours with key and the
// same session and messages return the episodes of the first call and
// store nothing; with others it is ErrIdempotencyConflict. The key is
// scoped to the subject and is at most 256 bytes.
func WithIdempotencyKey(key string) RememberOption {
	return func(o *rememberOptions) { o.idempotencyKey = key }
}

// WaitForExtraction makes Remember wait at most d for the extraction job
// of the messages before it returns. A negative d is invalid input and zero
// turns it off; without a ChatModel in Config there is no job to wait for.
func WaitForExtraction(d time.Duration) RememberOption {
	return func(o *rememberOptions) { o.extractWait = d }
}

// RecallOption changes what Recall returns.
type RecallOption func(*recallOptions)

type recallOptions struct {
	maxTokens      int
	sources        []Source
	sourcesSet     bool
	asOf           *time.Time
	includeHistory bool
}

// Source is a list of candidates that Recall can search.
type Source string

// The sources Recall searches; without the Sources option, all of them.
const (
	SourceFactsVector    Source = "facts.vector"
	SourceEpisodesVector Source = "episodes.vector"
)

// Sources limits Recall to the given sources; at least one is required.
func Sources(sources ...Source) RecallOption {
	return func(o *recallOptions) { o.sources, o.sourcesSet = sources, true }
}

// AsOf makes Recall return the facts valid at t instead of the active
// ones: those whose validity starts by t and ends after it, superseded ones
// included (FR-8).
func AsOf(t time.Time) RecallOption {
	return func(o *recallOptions) {
		u := t.UTC()
		o.asOf = &u
	}
}

// IncludeHistory makes Recall also return superseded facts; with AsOf,
// those whose validity ended by then.
func IncludeHistory() RecallOption {
	return func(o *recallOptions) { o.includeHistory = true }
}

// MaxTokens caps the estimated tokens of the returned facts and episodes,
// counted facts first; n must be positive. The default is 1500.
func MaxTokens(n int) RecallOption {
	return func(o *recallOptions) { o.maxTokens = n }
}
