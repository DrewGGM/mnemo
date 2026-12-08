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
}

// RememberResult identifies the episodes that Remember stored, in the order
// of its messages.
type RememberResult struct {
	EpisodeIDs [][16]byte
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

// Fact is a stored fact returned by Recall.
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
	// Score is the cosine similarity between the fact and the query.
	Score   float64
	Sources []FactSource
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
// the query, most similar first, and how long each stage took.
type RecallResult struct {
	Facts    []Fact
	Episodes []Episode
	Timings  Timings
}

// Timings is the duration of each stage of Recall.
type Timings struct {
	Embed      time.Duration
	Candidates time.Duration
	Total      time.Duration
}

// RememberOption changes how Remember stores messages.
type RememberOption func(*rememberOptions)

type rememberOptions struct {
	sessionID   string
	extractWait time.Duration
}

// WithSession stores the messages in session id. Sequence numbers are
// consecutive within a session; without this option the session is "".
func WithSession(id string) RememberOption {
	return func(o *rememberOptions) { o.sessionID = id }
}

// WaitForExtraction extracts facts from the stored messages before Remember
// returns, waiting at most d. A negative d is invalid input and zero turns
// it off; without a ChatModel in Config it has no effect.
func WaitForExtraction(d time.Duration) RememberOption {
	return func(o *rememberOptions) { o.extractWait = d }
}

// RecallOption changes what Recall returns.
type RecallOption func(*recallOptions)

type recallOptions struct {
	maxTokens  int
	sources    []Source
	sourcesSet bool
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

// MaxTokens caps the estimated tokens of the returned facts and episodes,
// counted facts first; n must be positive. The default is 1500.
func MaxTokens(n int) RecallOption {
	return func(o *recallOptions) { o.maxTokens = n }
}
