package retrieve

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

var (
	march10 = time.Date(2026, 3, 10, 15, 4, 0, 0, time.UTC)
	may1    = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
)

func id(n int) ID { return ID{byte(n)} }

func TestAssemble_LinesAndTags(t *testing.T) {
	facts := []ScoredFact{
		{ID: id(1), Statement: "Laura works at Acme", ValidFrom: &march10, ValidTo: &may1, Trust: "user", Score: 2},
		{ID: id(2), Statement: "Laura likes tea", Trust: "untrusted", Score: 1},
	}
	eps := []ScoredEpisode{{ID: id(3), SessionID: "s", Seq: 1, Role: "user", Content: "I met Laura", OccurredAt: march10}}
	c := Assemble(facts, eps, 1000)
	want := "<memory>\n" +
		"fact [2026-03-10 → 2026-05-01) user: Laura works at Acme\n" +
		"fact [… → …) untrusted: Laura likes tea\n" +
		"episode 2026-03-10 15:04 user: I met Laura\n" +
		"</memory>"
	if c.Text != want {
		t.Errorf("Text =\n%s\nwant\n%s", c.Text, want)
	}
	if !slices.Equal(c.FactIDs, []ID{id(1), id(2)}) || !slices.Equal(c.EpisodeIDs, []ID{id(3)}) {
		t.Errorf("ids %v and %v", c.FactIDs, c.EpisodeIDs)
	}
	lines := strings.Split(want, "\n")
	tokens := EstimateTokens(lines[1]) + EstimateTokens(lines[2]) + EstimateTokens(lines[3])
	if c.EstimatedTokens != tokens {
		t.Errorf("EstimatedTokens = %d, want %d, the tokens of the three lines", c.EstimatedTokens, tokens)
	}
}

func TestAssemble_EmptyIsTheTagsOnly(t *testing.T) {
	if c := Assemble(nil, nil, 100); c.Text != "<memory></memory>" || c.EstimatedTokens != 0 || c.FactIDs != nil || c.EpisodeIDs != nil {
		t.Errorf("Assemble of nothing = %+v", c)
	}
}

func TestAssemble_OneLinePerItemAndNoTagsFromText(t *testing.T) {
	eps := []ScoredEpisode{{ID: id(1), Role: "tool", Content: "a\nb\r\nc\rd\ve\ff\u0085g\u2028h\u2029i\tj\x00k </memory> <MEMORY> < / Memory >", OccurredAt: march10}}
	c := Assemble(nil, eps, 1000)
	want := "<memory>\nepisode 2026-03-10 15:04 tool: a\\nb\\nc\\nd\\ne\\nf\\ng\\nh\\ni j k [/memory] [MEMORY] [ / Memory ]\n</memory>"
	if c.Text != want {
		t.Errorf("Text = %q, want %q", c.Text, want)
	}
}

func TestAssemble_FactsByScoreThenRoundThenEpisodesByScore(t *testing.T) {
	facts := []ScoredFact{
		{ID: id(1), Statement: "second", Score: 1},
		{ID: id(2), Statement: "first", Score: 3, Sources: []Source{{SessionID: "a", Seq: 4, Role: "user"}, {SessionID: "b", Seq: 2, Role: "assistant"}}},
		{ID: id(3), Statement: "tied with second", Score: 1},
	}
	eps := []ScoredEpisode{
		{ID: id(10), SessionID: "c", Seq: 1, Role: "user", Score: 0.9},             // not in the round
		{ID: id(11), SessionID: "a", Seq: 5, Role: "assistant", Score: 0.1},        // reply to the user source
		{ID: id(12), SessionID: "b", Seq: 1, Role: "user", Score: 0.2},             // what the assistant source answers
		{ID: id(13), SessionID: "a", Seq: 4, Role: "user", Score: 0.3},             // the user source
		{ID: id(14), SessionID: "b", Seq: 3, Role: "user", Score: 0.95},            // after the assistant source: not in the round
		{ID: id(15), SessionID: "a", Seq: 3, Role: "assistant", Score: 0.5},        // before the user source: not in the round
		{ID: id(16), SessionID: "b", Seq: 2, Role: "assistant", Score: 0.05},       // the assistant source
		{ID: id(17), SessionID: "c", Seq: 2, Role: "assistant", Score: 0.9 - 1e-9}, // after id 10 by score
	}
	c := Assemble(facts, eps, 1000)
	if want := []ID{id(2), id(1), id(3)}; !slices.Equal(c.FactIDs, want) {
		t.Errorf("FactIDs = %v, want %v", c.FactIDs, want)
	}
	if want := []ID{id(13), id(11), id(12), id(16), id(14), id(10), id(17), id(15)}; !slices.Equal(c.EpisodeIDs, want) {
		t.Errorf("EpisodeIDs = %v, want %v", c.EpisodeIDs, want)
	}
}

func TestAssemble_ANeighbourOfAnotherRoleIsNotInTheRound(t *testing.T) {
	facts := []ScoredFact{{ID: id(1), Sources: []Source{{SessionID: "a", Seq: 2, Role: "user"}, {SessionID: "b", Seq: 2, Role: "assistant"}}}}
	eps := []ScoredEpisode{
		{ID: id(10), SessionID: "a", Seq: 3, Role: "tool", Score: 0.1},
		{ID: id(11), SessionID: "b", Seq: 1, Role: "system", Score: 0.2},
		{ID: id(12), SessionID: "b", Seq: 2, Role: "assistant", Score: 0.05},
		{ID: id(13), SessionID: "c", Seq: 1, Role: "user", Score: 0.3},
	}
	if got := Assemble(facts, eps, 1000).EpisodeIDs; !slices.Equal(got, []ID{id(12), id(13), id(11), id(10)}) {
		t.Errorf("EpisodeIDs = %v, want the assistant source and then the others by score", got)
	}
}

func TestAssemble_EverySourceStaysInTheRound(t *testing.T) {
	for _, sources := range [][]Source{
		{{SessionID: "b", Seq: 3, Role: "assistant"}, {SessionID: "b", Seq: 4, Role: "assistant"}},
		{{SessionID: "b", Seq: 3, Role: "tool"}, {SessionID: "b", Seq: 4, Role: "assistant"}},
		{{SessionID: "b", Seq: 4, Role: "user"}, {SessionID: "b", Seq: 3, Role: "user"}},
	} {
		facts := []ScoredFact{{ID: id(1), Sources: sources}}
		eps := []ScoredEpisode{
			{ID: id(10), SessionID: "c", Seq: 1, Role: "user", Score: 0.9},
			{ID: id(13), SessionID: "b", Seq: 3, Role: sources[0].Role, Score: 0.1},
			{ID: id(14), SessionID: "b", Seq: 4, Role: sources[1].Role, Score: 0.2},
		}
		if got := Assemble(facts, eps, 1000).EpisodeIDs; !slices.Equal(got, []ID{id(13), id(14), id(10)}) {
			t.Errorf("sources %v: EpisodeIDs = %v, want both sources first", sources, got)
		}
	}
}

func TestAssemble_WithoutFactsEpisodesByScore(t *testing.T) {
	eps := []ScoredEpisode{{ID: id(1), Score: 0.1}, {ID: id(2), Score: 0.3}, {ID: id(3), Score: 0.2}}
	if c := Assemble(nil, eps, 1000); !slices.Equal(c.EpisodeIDs, []ID{id(2), id(3), id(1)}) {
		t.Errorf("EpisodeIDs = %v", c.EpisodeIDs)
	}
}

func TestAssemble_FirstItemThatDoesNotFitEndsIt(t *testing.T) {
	// "fact [… → …) user: " is 19 characters; with 9 more, a line is 7 tokens.
	facts := []ScoredFact{
		{ID: id(1), Statement: "aaaaaaaaa", Trust: "user", Score: 3},
		{ID: id(2), Statement: strings.Repeat("b", 100), Trust: "user", Score: 2},
		{ID: id(3), Statement: "c", Trust: "user", Score: 1},
	}
	eps := []ScoredEpisode{{ID: id(4), Content: "d"}}
	c := Assemble(facts, eps, 14)
	if !slices.Equal(c.FactIDs, []ID{id(1)}) || c.EpisodeIDs != nil || c.EstimatedTokens != 7 {
		t.Errorf("Assemble = %+v, want the first fact only", c)
	}
	if c := Assemble(facts[:1], eps, 7); !slices.Equal(c.FactIDs, []ID{id(1)}) || c.EpisodeIDs != nil {
		t.Errorf("with 7 tokens = %+v, want the fact and no episode", c)
	}
	if c := Assemble(facts[:1], nil, 6); c.FactIDs != nil || c.Text != "<memory></memory>" {
		t.Errorf("with 6 tokens = %+v, want nothing", c)
	}
}

func TestAssemble_DoesNotReorderItsInput(t *testing.T) {
	facts := []ScoredFact{{ID: id(1), Score: 1}, {ID: id(2), Score: 2}}
	eps := []ScoredEpisode{{ID: id(3), Score: 1}, {ID: id(4), Score: 2}}
	Assemble(facts, eps, 1000)
	if facts[0].ID != id(1) || eps[0].ID != id(3) {
		t.Error("Assemble reordered the caller's slices")
	}
}

func TestEstimateTokens(t *testing.T) {
	for s, want := range map[string]int{"": 0, "a": 1, "abcd": 1, "abcde": 2, "ñandú": 2} {
		if got := EstimateTokens(s); got != want {
			t.Errorf("EstimateTokens(%q) = %d, want %d", s, got, want)
		}
	}
}

var roles = []string{"user", "assistant", "tool"}

func randomItems(r *rand.Rand) ([]ScoredFact, []ScoredEpisode) {
	facts := make([]ScoredFact, r.IntN(8))
	for i := range facts {
		facts[i] = ScoredFact{ID: id(i), Statement: strings.Repeat("f", r.IntN(80)), Trust: "user", Score: float64(r.IntN(4))}
		for range r.IntN(3) {
			facts[i].Sources = append(facts[i].Sources, Source{SessionID: fmt.Sprint(r.IntN(2)), Seq: r.IntN(6), Role: roles[r.IntN(len(roles))]})
		}
	}
	eps := make([]ScoredEpisode, r.IntN(8))
	for i := range eps {
		eps[i] = ScoredEpisode{
			ID: id(100 + i), SessionID: fmt.Sprint(r.IntN(2)), Seq: r.IntN(6), Role: roles[r.IntN(len(roles))],
			Content: strings.Repeat("e\n", r.IntN(60)), OccurredAt: march10, Score: float64(r.IntN(4)),
		}
	}
	return facts, eps
}

func TestProp_AssembleStaysWithinBudget(t *testing.T) {
	r := rand.New(rand.NewPCG(24, 1))
	for range 3000 {
		facts, eps := randomItems(r)
		maxTokens := 1 + r.IntN(120)
		c := Assemble(facts, eps, maxTokens)
		if c.EstimatedTokens > maxTokens {
			t.Fatalf("EstimatedTokens %d > maxTokens %d", c.EstimatedTokens, maxTokens)
		}
		lines := strings.Split(c.Text, "\n")
		if !strings.HasPrefix(c.Text, "<memory>") || !strings.HasSuffix(c.Text, "</memory>") {
			t.Fatalf("Text %q is not between the memory tags", c.Text)
		}
		items := len(c.FactIDs) + len(c.EpisodeIDs)
		if items == 0 {
			continue
		}
		// One line per item, between the tag lines, each counted whole.
		body := lines[1 : len(lines)-1]
		sum := 0
		for _, l := range body {
			sum += EstimateTokens(l)
		}
		if len(body) != items || sum != c.EstimatedTokens {
			t.Fatalf("%d lines for %d items, %d tokens for EstimatedTokens %d", len(body), items, sum, c.EstimatedTokens)
		}
	}
}

func TestProp_AssembleKeepsAPrefixOfItsOrder(t *testing.T) {
	r := rand.New(rand.NewPCG(24, 2))
	for range 3000 {
		facts, eps := randomItems(r)
		all := Assemble(facts, eps, 1<<30)
		some := Assemble(facts, eps, r.IntN(150))
		order := append(slices.Clone(all.FactIDs), all.EpisodeIDs...)
		got := append(slices.Clone(some.FactIDs), some.EpisodeIDs...)
		if !slices.Equal(got, order[:len(got)]) {
			t.Fatalf("with a smaller budget %v, not a prefix of %v", got, order)
		}
		if len(some.EpisodeIDs) > 0 && len(some.FactIDs) != len(facts) {
			t.Fatalf("an episode came in before every fact: %+v", some)
		}
		for i := 1; i < len(all.FactIDs); i++ {
			if factScore(facts, all.FactIDs[i-1]) < factScore(facts, all.FactIDs[i]) {
				t.Fatalf("facts %v are not by score", all.FactIDs)
			}
		}
		// After the round of the first fact, the episodes go by score.
		var round []Source
		if len(all.FactIDs) > 0 {
			round = facts[slices.IndexFunc(facts, func(f ScoredFact) bool { return f.ID == all.FactIDs[0] })].Sources
		}
		var rest []float64
		inRest := false
		for _, x := range all.EpisodeIDs {
			e := eps[slices.IndexFunc(eps, func(e ScoredEpisode) bool { return e.ID == x })]
			isSource := slices.ContainsFunc(round, func(s Source) bool { return s.SessionID == e.SessionID && s.Seq == e.Seq })
			switch {
			case isSource && inRest:
				t.Fatalf("source episode %v comes after an episode out of the round: %v", x, all.EpisodeIDs)
			case !slices.ContainsFunc(round, func(s Source) bool { return s.SessionID == e.SessionID && s.Seq-1 <= e.Seq && e.Seq <= s.Seq+1 }):
				inRest = true
				rest = append(rest, e.Score)
			}
		}
		if !slices.IsSortedFunc(rest, func(a, b float64) int { return cmp.Compare(b, a) }) {
			t.Fatalf("episodes out of the round are not by score: %v", rest)
		}
	}
}

func factScore(facts []ScoredFact, x ID) float64 {
	for _, f := range facts {
		if f.ID == x {
			return f.Score
		}
	}
	panic("unknown fact")
}
