package retrieve

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Source is the message a fact comes from.
type Source struct {
	SessionID string
	Seq       int
	Role      string
}

// ScoredFact is what the context needs of a recalled fact.
type ScoredFact struct {
	ID        ID
	Statement string
	ValidFrom *time.Time
	ValidTo   *time.Time
	Trust     string
	Score     float64
	Sources   []Source
}

// ScoredEpisode is what the context needs of a recalled episode.
type ScoredEpisode struct {
	ID         ID
	SessionID  string
	Seq        int
	Role       string
	Content    string
	OccurredAt time.Time
	Score      float64
}

// Context is the memory of a recall written for a model's prompt, with the
// items it holds, in its order.
type Context struct {
	Text       string
	FactIDs    []ID
	EpisodeIDs []ID
	// EstimatedTokens counts the lines of the items, not the <memory> tags.
	EstimatedTokens int
}

// EstimateTokens counts the characters of s / 4, rounded up (AD-4).
func EstimateTokens(s string) int {
	return (utf8.RuneCountInString(s) + 3) / 4
}

// Assemble writes, between <memory> and </memory>, one line per fact, from
// the highest score down, then the round the first fact comes from, then
// one line per other episode, from the highest score down, while the
// estimated tokens of the lines fit in maxTokens; the first item that does
// not fit ends it, so no item is cut. A fact's line holds its validity, its
// trust and its statement; an episode's, its date, its role and its
// content. The round of a message is the message, the reply that follows a
// user message and the user message an assistant one answers, as far as
// episodes holds them. Equal scores keep the order of the input.
func Assemble(facts []ScoredFact, episodes []ScoredEpisode, maxTokens int) Context {
	facts = slices.Clone(facts)
	slices.SortStableFunc(facts, func(a, b ScoredFact) int { return cmp.Compare(b.Score, a.Score) })
	var c Context
	var lines []string
	fits := func(line string) bool {
		n := EstimateTokens(line)
		if c.EstimatedTokens+n > maxTokens {
			return false
		}
		c.EstimatedTokens += n
		lines = append(lines, line)
		return true
	}
	for _, f := range facts {
		if !fits(factLine(f)) {
			return c.withText(lines)
		}
		c.FactIDs = append(c.FactIDs, f.ID)
	}
	var round []Source
	if len(facts) > 0 {
		round = facts[0].Sources
	}
	for _, e := range orderEpisodes(episodes, round) {
		if !fits(episodeLine(e)) {
			break
		}
		c.EpisodeIDs = append(c.EpisodeIDs, e.ID)
	}
	return c.withText(lines)
}

// orderEpisodes puts first, in session and seq order, the episodes of the
// rounds of sources, and then the others from the highest score down.
func orderEpisodes(episodes []ScoredEpisode, sources []Source) []ScoredEpisode {
	type key struct {
		session string
		seq     int
	}
	// The role a message must have to be in a round; "" for any, which a
	// source keeps whatever the neighbours of the other sources are.
	inRound := map[key]string{}
	for _, s := range sources {
		inRound[key{s.SessionID, s.Seq}] = ""
	}
	for _, s := range sources {
		var k key
		var role string
		switch s.Role {
		case "user":
			k, role = key{s.SessionID, s.Seq + 1}, "assistant"
		case "assistant":
			k, role = key{s.SessionID, s.Seq - 1}, "user"
		default:
			continue
		}
		if _, ok := inRound[k]; !ok {
			inRound[k] = role
		}
	}
	var first, rest []ScoredEpisode
	for _, e := range episodes {
		if role, ok := inRound[key{e.SessionID, e.Seq}]; ok && (role == "" || role == e.Role) {
			first = append(first, e)
		} else {
			rest = append(rest, e)
		}
	}
	slices.SortStableFunc(first, func(a, b ScoredEpisode) int {
		return cmp.Or(cmp.Compare(a.SessionID, b.SessionID), cmp.Compare(a.Seq, b.Seq))
	})
	slices.SortStableFunc(rest, func(a, b ScoredEpisode) int { return cmp.Compare(b.Score, a.Score) })
	return append(first, rest...)
}

func (c Context) withText(lines []string) Context {
	if len(lines) == 0 {
		c.Text = "<memory></memory>"
		return c
	}
	c.Text = "<memory>\n" + strings.Join(lines, "\n") + "\n</memory>"
	return c
}

const dateLayout = "2006-01-02"

// factLine is "fact [from → to) trust: statement", with … for an open end.
func factLine(f ScoredFact) string {
	return "fact [" + bound(f.ValidFrom) + " → " + bound(f.ValidTo) + ") " + f.Trust + ": " + oneLine(f.Statement)
}

func bound(t *time.Time) string {
	if t == nil {
		return "…"
	}
	return t.UTC().Format(dateLayout)
}

// episodeLine is "episode date time role: content".
func episodeLine(e ScoredEpisode) string {
	return "episode " + e.OccurredAt.UTC().Format("2006-01-02 15:04") + " " + e.Role + ": " + oneLine(e.Content)
}

// memoryTag matches the tags that delimit the context, which a stored text
// must not be able to close or open (TH-3).
var memoryTag = regexp.MustCompile(`(?i)<(\s*/?\s*memory\s*)>`)

// oneLine writes every line break of s (CR LF, LF, CR, VT, FF, NEL and the
// Unicode line and paragraph separators) as \n and any other control
// character as a space, so an item is one line and no text can start a
// line of its own, and the memory tags of s with square brackets.
func oneLine(s string) string {
	var b strings.Builder
	s = strings.ReplaceAll(s, "\r\n", "\n")
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\v' || r == '\f' || r == '\u0085' || r == '\u2028' || r == '\u2029':
			b.WriteString(`\n`)
		case unicode.IsControl(r):
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return memoryTag.ReplaceAllString(b.String(), "[$1]")
}
