package resolve

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

var (
	t0      = time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	t1      = time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	now     = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	newID   = [16]byte{0xc0}
	oldID   = [16]byte{0x0a}
	otherID = [16]byte{0x0b}
	chainID = [16]byte{0xcc}
)

func at(t time.Time) *time.Time { return &t }

// active is the fact "the user lives in Bogotá" since t0.
func active() Fact {
	return Fact{ID: oldID, ChainID: chainID, Status: StatusActive, Trust: TrustUser, ValidFrom: at(t0)}
}

func supersedeOld() Verdict { return Verdict{Kind: VerdictSupersede, Targets: [][16]byte{oldID}} }

func mustPlan(t *testing.T, c Candidate, existing []Fact, v Verdict) []Transition {
	t.Helper()
	trs, err := Plan(c, existing, v, now)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	return trs
}

// Plan never produces active to retracted, active to archived or the two
// transitions out of quarantine (retraction, decay and release are other
// tasks): the table is their only test here.
func TestCanTransition(t *testing.T) {
	cases := []struct {
		name     string
		from, to Status
		want     bool
	}{
		{"quarantined to active (released)", StatusQuarantined, StatusActive, true},
		{"quarantined to retracted (discarded)", StatusQuarantined, StatusRetracted, true},
		{"active to superseded", StatusActive, StatusSuperseded, true},
		{"active to retracted", StatusActive, StatusRetracted, true},
		{"active to archived", StatusActive, StatusArchived, true},
		{"archived to active (confirmed again)", StatusArchived, StatusActive, true},
		{"superseded to active is forbidden", StatusSuperseded, StatusActive, false},
		{"retracted to active is forbidden", StatusRetracted, StatusActive, false},
		{"archived to superseded is forbidden", StatusArchived, StatusSuperseded, false},
		{"superseded to retracted", StatusSuperseded, StatusRetracted, false},
		{"retracted to quarantined", StatusRetracted, StatusQuarantined, false},
		{"active to quarantined", StatusActive, StatusQuarantined, false},
		{"quarantined to superseded", StatusQuarantined, StatusSuperseded, false},
		{"active to active", StatusActive, StatusActive, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := CanTransition(c.from, c.to); got != c.want {
				t.Errorf("CanTransition(%s, %s) = %v, want %v", c.from, c.to, got, c.want)
			}
		})
	}
}

// The forbidden transitions of the diagram, reached through a verdict.
func TestPlan_ForbiddenTransitionsFail(t *testing.T) {
	cases := []struct {
		name   string
		status Status
		v      Verdict
	}{
		{"superseded to active", StatusSuperseded, Verdict{Kind: VerdictDuplicate, Targets: [][16]byte{oldID}}},
		{"retracted to active", StatusRetracted, Verdict{Kind: VerdictDuplicate, Targets: [][16]byte{oldID}}},
		{"archived to superseded", StatusArchived, supersedeOld()},
		{"superseded to superseded", StatusSuperseded, supersedeOld()},
		{"quarantined released by repetition", StatusQuarantined, Verdict{Kind: VerdictDuplicate, Targets: [][16]byte{oldID}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := active()
			f.Status = c.status
			_, err := Plan(Candidate{ID: newID, Trust: TrustUser, ValidFrom: at(t1)}, []Fact{f}, c.v, now)
			if !errors.Is(err, ErrInvalidVerdict) {
				t.Errorf("Plan = %v, want ErrInvalidVerdict", err)
			}
		})
	}
}

func TestPlan_SupersedeInsertsInChainAndClosesOld(t *testing.T) {
	trs := mustPlan(t, Candidate{ID: newID, Trust: TrustUser, ValidFrom: at(t1)}, []Fact{active()}, supersedeOld())
	if len(trs) != 2 {
		t.Fatalf("transitions = %+v, want an insertion and a supersession", trs)
	}
	ins, sup := trs[0], trs[1]
	if ins.Kind != TransitionInsert || ins.FactID != newID || ins.NewFact == nil ||
		ins.NewFact.Status != StatusActive || ins.NewFact.ChainID != chainID || !ins.NewFact.ValidFrom.Equal(t1) {
		t.Errorf("insertion = %+v %+v, want the new fact active in the old chain from t1", ins, ins.NewFact)
	}
	if sup.Kind != TransitionSupersede || sup.FactID != oldID || sup.SupersededBy == nil || *sup.SupersededBy != newID ||
		sup.ValidTo == nil || !sup.ValidTo.Equal(t1) {
		t.Errorf("supersession = %+v, want the old fact closed at t1 and pointing to the new one", sup)
	}
}

func TestPlan_SupersedeEveryTarget(t *testing.T) {
	other := active()
	other.ID, other.ChainID = otherID, [16]byte{0xdd}
	v := Verdict{Kind: VerdictSupersede, Targets: [][16]byte{oldID, otherID}}
	trs := mustPlan(t, Candidate{ID: newID, Trust: TrustUser, ValidFrom: at(t1)}, []Fact{active(), other}, v)
	if len(trs) != 3 || trs[0].NewFact.ChainID != chainID || trs[1].FactID != oldID || trs[2].FactID != otherID {
		t.Errorf("transitions = %+v, want the new fact in the first target's chain and both targets superseded", trs)
	}
}

func TestPlan_EarlierCandidateIsHistorical(t *testing.T) {
	c := Candidate{ID: newID, Trust: TrustUser, ValidFrom: at(t0.AddDate(-2, 0, 0))}
	trs := mustPlan(t, c, []Fact{active()}, supersedeOld())
	if len(trs) != 1 {
		t.Fatalf("transitions = %+v, want only the historical insertion", trs)
	}
	h := trs[0]
	if h.Kind != TransitionInsertHistorical || h.NewFact == nil || h.NewFact.Status != StatusSuperseded ||
		h.NewFact.ChainID != chainID || h.NewFact.ValidTo == nil || !h.NewFact.ValidTo.Equal(t0) ||
		h.NewFact.SupersededBy == nil || *h.NewFact.SupersededBy != oldID {
		t.Errorf("transition = %+v %+v, want a superseded fact of the chain ending at t0", h, h.NewFact)
	}
}

// The boundaries of the active fact's validity [t0, t1).
func TestPlan_ValidityBoundaries(t *testing.T) {
	bounded := active()
	bounded.ValidTo = at(t1)
	cases := []struct {
		name     string
		from     *time.Time
		kind     TransitionKind
		closedAt time.Time // valid_to of the old fact, or of the historical one
	}{
		{"valid_from - 1ns is history", at(t0.Add(-time.Nanosecond)), TransitionInsertHistorical, t0},
		{"valid_from supersedes", at(t0), TransitionInsert, t0},
		{"valid_to - 1ns supersedes", at(t1.Add(-time.Nanosecond)), TransitionInsert, t1.Add(-time.Nanosecond)},
		{"valid_to keeps the old end", at(t1), TransitionInsert, t1},
		{"after valid_to keeps the old end", at(t1.Add(time.Hour)), TransitionInsert, t1},
		{"open start is history", nil, TransitionInsertHistorical, t0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			trs := mustPlan(t, Candidate{ID: newID, Trust: TrustUser, ValidFrom: c.from}, []Fact{bounded}, supersedeOld())
			if trs[0].Kind != c.kind {
				t.Fatalf("first transition = %v, want %v", trs[0].Kind, c.kind)
			}
			end := trs[0].NewFact.ValidTo
			if c.kind == TransitionInsert {
				end = trs[1].ValidTo
			}
			if end == nil || !end.Equal(c.closedAt) {
				t.Errorf("closed at %v, want %v", end, c.closedAt)
			}
		})
	}
}

func TestPlan_UndatedFactsCloseAtNow(t *testing.T) {
	undated := active()
	undated.ValidFrom = nil
	trs := mustPlan(t, Candidate{ID: newID, Trust: TrustUser}, []Fact{undated}, supersedeOld())
	if len(trs) != 2 || trs[1].ValidTo == nil || !trs[1].ValidTo.Equal(now) ||
		trs[0].NewFact.ValidFrom == nil || !trs[0].NewFact.ValidFrom.Equal(now) {
		t.Errorf("transitions = %+v, want the old fact closed and the new one started at now", trs)
	}
}

// A candidate that ended without a known start is history even of a fact
// without one.
func TestPlan_EndedUndatedCandidateIsHistorical(t *testing.T) {
	undated := active()
	undated.ValidFrom = nil
	trs := mustPlan(t, Candidate{ID: newID, Trust: TrustUser, ValidTo: at(t0)}, []Fact{undated}, supersedeOld())
	if len(trs) != 1 || trs[0].Kind != TransitionInsertHistorical || !trs[0].NewFact.ValidTo.Equal(t0) {
		t.Errorf("transitions = %+v, want history ending at its own end", trs)
	}
}

// A candidate that starts between two targets is history of the later one,
// and the earlier one stays active.
func TestPlan_CandidateBetweenTargetsIsHistoryOfTheLater(t *testing.T) {
	later := active()
	later.ID, later.ChainID, later.ValidFrom = otherID, [16]byte{0xdd}, at(t1)
	v := Verdict{Kind: VerdictSupersede, Targets: [][16]byte{oldID, otherID}}
	trs := mustPlan(t, Candidate{ID: newID, Trust: TrustUser, ValidFrom: at(t0.AddDate(0, 1, 0))}, []Fact{active(), later}, v)
	if len(trs) != 1 || trs[0].Kind != TransitionInsertHistorical || *trs[0].NewFact.SupersededBy != otherID ||
		!trs[0].NewFact.ValidTo.Equal(t1) {
		t.Errorf("transitions = %+v, want only history of the fact that starts at t1", trs)
	}
}

func TestPlan_InvalidCandidateFails(t *testing.T) {
	cases := []struct {
		name string
		c    Candidate
	}{
		{"ends before it starts", Candidate{ID: newID, Trust: TrustUser, ValidFrom: at(t1), ValidTo: at(t0)}},
		{"unknown trust", Candidate{ID: newID, Trust: "admin", ValidFrom: at(t1)}},
		{"no trust", Candidate{ID: newID, ValidFrom: at(t1)}},
		{"ID of an existing fact", Candidate{ID: oldID, Trust: TrustUser, ValidFrom: at(t1)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := Plan(c.c, []Fact{active()}, Verdict{Kind: VerdictAdd}, now); !errors.Is(err, ErrInvalidCandidate) {
				t.Errorf("Plan = %v, want ErrInvalidCandidate", err)
			}
		})
	}
}

func TestPlan_HistoricalKeepsItsOwnEarlierEnd(t *testing.T) {
	c := Candidate{ID: newID, Trust: TrustUser, ValidFrom: at(t0.AddDate(-3, 0, 0)), ValidTo: at(t0.AddDate(-2, 0, 0))}
	trs := mustPlan(t, c, []Fact{active()}, supersedeOld())
	if end := trs[0].NewFact.ValidTo; end == nil || !end.Equal(t0.AddDate(-2, 0, 0)) {
		t.Errorf("historical valid_to = %v, want the candidate's own end", end)
	}
}

func TestPlan_DuplicateOnlyConfirms(t *testing.T) {
	for _, status := range []Status{StatusActive, StatusArchived} {
		t.Run(string(status), func(t *testing.T) {
			f := active()
			f.Status = status
			trs := mustPlan(t, Candidate{ID: newID, Trust: TrustUser, ValidFrom: at(t1)}, []Fact{f},
				Verdict{Kind: VerdictDuplicate, Targets: [][16]byte{oldID}})
			if len(trs) != 1 || trs[0].Kind != TransitionConfirm || trs[0].FactID != oldID || trs[0].NewFact != nil {
				t.Errorf("transitions = %+v, want only a confirmation of the target", trs)
			}
		})
	}
}

func TestPlan_LessTrustedCannotSupersede(t *testing.T) {
	cases := []struct {
		name          string
		old, new      Trust
		wantQuarantin bool
	}{
		{"assistant over user", TrustUser, TrustAssistant, true},
		{"untrusted over user", TrustUser, TrustUntrusted, true},
		{"untrusted over assistant", TrustAssistant, TrustUntrusted, true},
		{"user over assistant", TrustAssistant, TrustUser, false},
		{"assistant over assistant", TrustAssistant, TrustAssistant, false},
		{"untrusted over untrusted", TrustUntrusted, TrustUntrusted, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := active()
			f.Trust = c.old
			trs := mustPlan(t, Candidate{ID: newID, Trust: c.new, ValidFrom: at(t1)}, []Fact{f}, supersedeOld())
			quarantined := len(trs) == 1 && trs[0].Kind == TransitionInsert && trs[0].NewFact.Status == StatusQuarantined &&
				trs[0].NewFact.ChainID == newID
			if quarantined != c.wantQuarantin {
				t.Errorf("transitions = %+v, want quarantined %v", trs, c.wantQuarantin)
			}
		})
	}
}

func TestPlan_AddStartsChain(t *testing.T) {
	c := Candidate{ID: newID, Trust: TrustAssistant, ValidFrom: at(t1), ValidTo: at(now)}
	trs := mustPlan(t, c, []Fact{active()}, Verdict{Kind: VerdictAdd})
	want := Fact{ID: newID, ChainID: newID, Status: StatusActive, Trust: TrustAssistant, ValidFrom: c.ValidFrom, ValidTo: c.ValidTo}
	if len(trs) != 1 || trs[0].Kind != TransitionInsert || *trs[0].NewFact != want {
		t.Errorf("transitions = %+v, want the candidate active in a chain of its own", trs)
	}
}

func TestPlan_RejectChangesNothing(t *testing.T) {
	if trs := mustPlan(t, Candidate{ID: newID, Trust: TrustUser}, []Fact{active()}, Verdict{Kind: VerdictReject}); len(trs) != 0 {
		t.Errorf("transitions = %+v, want none", trs)
	}
}

func TestPlan_InvalidVerdictFails(t *testing.T) {
	cases := []struct {
		name string
		v    Verdict
	}{
		{"target not among the existing", Verdict{Kind: VerdictSupersede, Targets: [][16]byte{otherID}}},
		{"duplicate of an unknown fact", Verdict{Kind: VerdictDuplicate, Targets: [][16]byte{otherID}}},
		{"supersede without targets", Verdict{Kind: VerdictSupersede}},
		{"duplicate of two facts", Verdict{Kind: VerdictDuplicate, Targets: [][16]byte{oldID, otherID}}},
		{"supersede of a target named twice", Verdict{Kind: VerdictSupersede, Targets: [][16]byte{oldID, oldID}}},
		{"add with a target", Verdict{Kind: VerdictAdd, Targets: [][16]byte{oldID}}},
		{"reject with a target", Verdict{Kind: VerdictReject, Targets: [][16]byte{oldID}}},
		{"unknown kind", Verdict{Kind: 0}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Plan(Candidate{ID: newID, Trust: TrustUser, ValidFrom: at(t1)}, []Fact{active()}, c.v, now)
			if !errors.Is(err, ErrInvalidVerdict) {
				t.Errorf("Plan = %v, want ErrInvalidVerdict", err)
			}
		})
	}
}

// Among several targets that start after the candidate, its history ends
// where the first of them starts, whatever the order of the targets.
func TestPlan_HistoricalJoinsTheFirstLaterTarget(t *testing.T) {
	later := active()
	later.ID, later.ChainID, later.ValidFrom = otherID, [16]byte{0xdd}, at(t1)
	v := Verdict{Kind: VerdictSupersede, Targets: [][16]byte{otherID, oldID}}
	trs := mustPlan(t, Candidate{ID: newID, Trust: TrustUser, ValidFrom: at(t0.AddDate(-1, 0, 0))}, []Fact{active(), later}, v)
	h := trs[0].NewFact
	if len(trs) != 1 || h.ChainID != chainID || !h.ValidTo.Equal(t0) || *h.SupersededBy != oldID {
		t.Errorf("transitions = %+v %+v, want history of the fact that starts at t0", trs, h)
	}
}

// pureImports are the only packages the core may import: none does I/O.
var pureImports = []string{"errors", "fmt", "slices", "time"}

// clockFuncs are the functions of package time that read or wait on the
// clock.
var clockFuncs = []string{"Now", "Since", "Until", "After", "AfterFunc", "Tick", "NewTimer", "NewTicker", "Sleep"}

// TestPackage_NoIONorClock reads the package's own sources: it imports no
// I/O and never asks the clock for the time, which Plan receives instead.
func TestPackage_NoIONorClock(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		timeName := ""
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			if !slices.Contains(pureImports, path) {
				t.Errorf("%s imports %s", name, path)
			}
			if path == "time" {
				timeName = "time"
				if imp.Name != nil {
					timeName = imp.Name.Name
				}
				if timeName == "." {
					t.Errorf("%s dot-imports time, which hides its clock calls", name)
				}
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if x, ok := sel.X.(*ast.Ident); ok && x.Name == timeName && slices.Contains(clockFuncs, sel.Sel.Name) {
					t.Errorf("%s reads the clock with time.%s", name, sel.Sel.Name)
				}
			}
			return true
		})
	}
}
