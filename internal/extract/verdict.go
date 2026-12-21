package extract

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/DrewGGM/mnemo/internal/provider"
	"github.com/DrewGGM/mnemo/internal/resolve"
)

//go:embed prompts/verdict_v1.txt
var verdictPromptFile string

var verdictPrompt = withoutVersionLine(verdictPromptFile)

const verdictSchema = `{"type":"object","additionalProperties":false,"required":["verdicts"],"properties":{"verdicts":{"type":"array","items":{"type":"object","additionalProperties":false,
"required":["candidate","verdict","targets"],
"properties":{"candidate":{"type":"integer"},"verdict":{"type":"string","enum":["add","supersede","duplicate","reject"]},
"targets":{"type":"array","items":{"type":"string"}}}}}}}`

var verdictKinds = map[string]resolve.VerdictKind{
	"add": resolve.VerdictAdd, "supersede": resolve.VerdictSupersede,
	"duplicate": resolve.VerdictDuplicate, "reject": resolve.VerdictReject,
}

// Neighbour is a stored fact that a candidate may replace or repeat.
type Neighbour struct {
	ID        [16]byte
	Statement string
	ValidFrom *time.Time
	ValidTo   *time.Time
}

// Verdicts returns a verdict for every candidate, by its index in cands.
// Without neighbours a candidate is added, and with a neighbour whose
// statement normalizes to the same text it is that neighbour's duplicate,
// both without calling the model. The rest go to the model in one call,
// retried once if the answer does not follow the schema, as Extract does. A
// verdict that names a fact not presented for its candidate, or no verdict
// at all, adds the candidate; the targets of add and reject are ignored, and
// two verdicts for one candidate do not follow the schema. Usage adds up the
// calls.
func Verdicts(ctx context.Context, chat ChatModel, cands []Candidate, neighbours map[int][]Neighbour) (map[int]resolve.Verdict, provider.Usage, error) {
	verdicts := make(map[int]resolve.Verdict, len(cands))
	var ask []int
	for i, c := range cands {
		verdicts[i] = resolve.Verdict{Kind: resolve.VerdictAdd}
		ns := neighbours[i]
		if same, ok := SameStatement(c.Statement, ns); ok {
			verdicts[i] = resolve.Verdict{Kind: resolve.VerdictDuplicate, Targets: [][16]byte{same}}
		} else if len(ns) > 0 {
			ask = append(ask, i)
		}
	}
	if len(ask) == 0 {
		return verdicts, provider.Usage{}, nil
	}
	b := newBallot(cands, neighbours, ask)
	req := provider.ChatRequest{System: verdictPrompt, User: b.userTurn(), JSONSchema: []byte(verdictSchema)}
	usage, err := complete(ctx, chat, req, func(text string) error { return b.parse(text, verdicts) })
	if err != nil {
		return nil, usage, fmt.Errorf("verdicts: %w", err)
	}
	return verdicts, usage, nil
}

// SameStatement returns the first of ns whose statement says what statement
// says, apart from case, accents, articles and final punctuation.
func SameStatement(statement string, ns []Neighbour) ([16]byte, bool) {
	norm := normalizeStatement(statement)
	for _, n := range ns {
		if normalizeStatement(n.Statement) == norm {
			return n.ID, true
		}
	}
	return [16]byte{}, false
}

// normalizeStatement is NormalizeName without the final punctuation, which
// does not change what a statement says.
func normalizeStatement(s string) string {
	return strings.TrimRight(NormalizeName(s), ".!?; ")
}

// ballot is what the model is asked: the candidates of ask with their
// neighbours, which it names by labels F1, F2, … rather than by identifier,
// so that it cannot name a stored fact it was not shown.
type ballot struct {
	cands      []Candidate
	neighbours map[int][]Neighbour
	ask        []int
	ids        map[string][16]byte
	labels     map[[16]byte]string
}

func newBallot(cands []Candidate, neighbours map[int][]Neighbour, ask []int) ballot {
	b := ballot{cands: cands, neighbours: neighbours, ask: ask, ids: map[string][16]byte{}, labels: map[[16]byte]string{}}
	for _, i := range ask {
		for _, n := range neighbours[i] {
			if _, ok := b.labels[n.ID]; !ok {
				label := "F" + strconv.Itoa(len(b.labels)+1)
				b.labels[n.ID], b.ids[label] = label, n.ID
			}
		}
	}
	return b
}

type storedFact struct {
	ID        string `json:"id"`
	Statement string `json:"statement"`
	ValidFrom string `json:"valid_from"`
	ValidTo   string `json:"valid_to"`
}

type ballotCandidate struct {
	Candidate int          `json:"candidate"`
	Statement string       `json:"statement"`
	ValidFrom string       `json:"valid_from"`
	ValidTo   string       `json:"valid_to"`
	Facts     []storedFact `json:"stored_facts"`
}

// userTurn encodes the ballot as JSON, so a statement cannot forge the
// structure of the turn.
func (b ballot) userTurn() string {
	out := make([]ballotCandidate, len(b.ask))
	for k, i := range b.ask {
		c := b.cands[i]
		out[k] = ballotCandidate{Candidate: i, Statement: c.Statement, ValidFrom: day(c.ValidFrom), ValidTo: day(c.ValidTo)}
		for _, n := range b.neighbours[i] {
			out[k].Facts = append(out[k].Facts, storedFact{b.labels[n.ID], n.Statement, day(n.ValidFrom), day(n.ValidTo)})
		}
	}
	// Marshal cannot fail on strings, ints and slices of them.
	text, _ := json.Marshal(struct {
		Candidates []ballotCandidate `json:"candidates"`
	}{out})
	return string(text)
}

func day(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.DateOnly)
}

type rawVerdict struct {
	Candidate *int      `json:"candidate"`
	Verdict   *string   `json:"verdict"`
	Targets   *[]string `json:"targets"`
}

// parse checks text against the schema and records in verdicts the verdict
// of every asked candidate. Like
// Extract's, its errors never quote the answer.
func (b ballot) parse(text string, verdicts map[int]resolve.Verdict) error {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	var out struct {
		Verdicts *[]rawVerdict `json:"verdicts"`
	}
	if err := dec.Decode(&out); err != nil {
		return decodeError(err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("%w: data after the JSON object", ErrInvalidOutput)
	}
	if out.Verdicts == nil {
		return fmt.Errorf("%w: missing property verdicts", ErrInvalidOutput)
	}
	parsed := make(map[int]resolve.Verdict, len(*out.Verdicts))
	for i, r := range *out.Verdicts {
		if r.Candidate == nil || r.Verdict == nil || r.Targets == nil {
			return fmt.Errorf("%w: verdicts[%d]: missing property", ErrInvalidOutput, i)
		}
		kind, ok := verdictKinds[*r.Verdict]
		if !ok {
			return fmt.Errorf("%w: verdicts[%d]: unknown verdict", ErrInvalidOutput, i)
		}
		if !slices.Contains(b.ask, *r.Candidate) {
			continue
		}
		if _, twice := parsed[*r.Candidate]; twice {
			return fmt.Errorf("%w: verdicts[%d]: a second verdict for its candidate", ErrInvalidOutput, i)
		}
		parsed[*r.Candidate] = b.verdict(*r.Candidate, kind, *r.Targets)
	}
	for i, v := range parsed {
		verdicts[i] = v
	}
	return nil
}

// verdict is the verdict for candidate i, or add if a target is not a label
// presented for it.
func (b ballot) verdict(i int, kind resolve.VerdictKind, labels []string) resolve.Verdict {
	v := resolve.Verdict{Kind: kind}
	if kind == resolve.VerdictAdd || kind == resolve.VerdictReject {
		return v
	}
	for _, l := range labels {
		id, ok := b.ids[l]
		if !ok || !slices.ContainsFunc(b.neighbours[i], func(n Neighbour) bool { return n.ID == id }) {
			return resolve.Verdict{Kind: resolve.VerdictAdd}
		}
		v.Targets = append(v.Targets, id)
	}
	return v
}
