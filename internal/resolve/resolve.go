// Package resolve decides what a new candidate fact does to the facts it
// conflicts with (FR-6, FR-7, ADR-0002): the model proposes a verdict and
// Plan turns it into the transitions the lifecycle allows. It is pure: no
// I/O and no clock; the caller passes the time and applies the result.
package resolve

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

// Status is the state of a fact (docs/architecture.md, lifecycle of a fact).
type Status string

const (
	StatusActive      Status = "active"
	StatusSuperseded  Status = "superseded"
	StatusRetracted   Status = "retracted"
	StatusArchived    Status = "archived"
	StatusQuarantined Status = "quarantined"
)

// legal are the transitions of the lifecycle diagram, besides purging,
// which removes the fact instead of changing its state.
var legal = map[[2]Status]bool{
	{StatusQuarantined, StatusActive}:    true,
	{StatusQuarantined, StatusRetracted}: true,
	{StatusActive, StatusSuperseded}:     true,
	{StatusActive, StatusRetracted}:      true,
	{StatusActive, StatusArchived}:       true,
	{StatusArchived, StatusActive}:       true,
}

// CanTransition reports whether a fact may go from one status to another.
func CanTransition(from, to Status) bool {
	return legal[[2]Status{from, to}]
}

// Trust is how far a fact's sources are trusted; a fact can only be
// superseded by one at least as trusted.
type Trust string

const (
	TrustUser      Trust = "user"
	TrustAssistant Trust = "assistant"
	TrustUntrusted Trust = "untrusted"
)

func (t Trust) rank() int {
	switch t {
	case TrustUser:
		return 2
	case TrustAssistant:
		return 1
	}
	return 0
}

// Fact is a stored fact as resolution sees it. A nil ValidFrom is an open
// start, earlier than any date; a nil ValidTo, an open end.
type Fact struct {
	ID           [16]byte
	ChainID      [16]byte
	Status       Status
	Trust        Trust
	ValidFrom    *time.Time
	ValidTo      *time.Time
	SupersededBy *[16]byte
}

// Candidate is a new fact to place. ID is the identifier the caller will
// store it under; a fact that starts a chain uses it as the chain's too.
type Candidate struct {
	ID        [16]byte
	Trust     Trust
	ValidFrom *time.Time
	ValidTo   *time.Time
}

// VerdictKind is what the model says a candidate is.
type VerdictKind int

const (
	// VerdictAdd: a new fact, unrelated to the existing ones.
	VerdictAdd VerdictKind = iota + 1
	// VerdictSupersede: it replaces its targets.
	VerdictSupersede
	// VerdictDuplicate: it says again what its single target says.
	VerdictDuplicate
	// VerdictReject: it is not worth storing.
	VerdictReject
)

// Verdict is the model's decision about one candidate. Targets are facts of
// the existing ones Plan receives: one or more for VerdictSupersede, exactly
// one for VerdictDuplicate, none otherwise.
type Verdict struct {
	Kind    VerdictKind
	Targets [][16]byte
}

// TransitionKind is one change to the stored facts.
type TransitionKind int

const (
	// TransitionInsert stores NewFact, active or quarantined.
	TransitionInsert TransitionKind = iota + 1
	// TransitionSupersede turns fact FactID superseded, with ValidTo and
	// SupersededBy.
	TransitionSupersede
	// TransitionConfirm records that fact FactID, active or archived, was
	// said again: its last_confirmed_at moves to now and, if archived, it is
	// active again.
	TransitionConfirm
	// TransitionInsertHistorical stores NewFact already superseded by the
	// active fact of its chain, before which it was true.
	TransitionInsertHistorical
)

// Transition is one change Plan asks the caller to apply. FactID is the
// fact it changes or, for an insertion, the candidate's ID. SupersededBy and
// ValidTo belong to TransitionSupersede; an insertion carries its fact whole
// in NewFact.
type Transition struct {
	Kind         TransitionKind
	FactID       [16]byte
	SupersededBy *[16]byte
	ValidTo      *time.Time
	NewFact      *Fact
}

var (
	// ErrInvalidVerdict is a verdict that does not fit the existing facts:
	// the wrong number of targets, a target named twice or that Plan was not
	// given, or a transition the lifecycle forbids.
	ErrInvalidVerdict = errors.New("resolve: invalid verdict")
	// ErrInvalidCandidate is a candidate that cannot be stored: its validity
	// ends before it starts, its trust is unknown, or its ID is already a
	// fact's.
	ErrInvalidCandidate = errors.New("resolve: invalid candidate")
)

// Plan returns the transitions that place c among existing according to v.
// now is when c starts if it supersedes and has no date at all. All
// transitions are applied together or not at all.
func Plan(c Candidate, existing []Fact, v Verdict, now time.Time) ([]Transition, error) {
	if err := checkCandidate(c, existing); err != nil {
		return nil, err
	}
	targets, err := findTargets(existing, v)
	if err != nil {
		return nil, err
	}
	switch v.Kind {
	case VerdictAdd:
		return []Transition{insert(c, StatusActive)}, nil
	case VerdictDuplicate:
		return confirm(targets[0])
	case VerdictSupersede:
		return supersede(c, targets, now)
	default: // VerdictReject: findTargets refused any other kind
		return nil, nil
	}
}

func checkCandidate(c Candidate, existing []Fact) error {
	switch {
	case c.ValidFrom != nil && c.ValidTo != nil && c.ValidTo.Before(*c.ValidFrom):
		return fmt.Errorf("%w: valid_to before valid_from", ErrInvalidCandidate)
	case c.Trust != TrustUser && c.Trust != TrustAssistant && c.Trust != TrustUntrusted:
		return fmt.Errorf("%w: trust %q", ErrInvalidCandidate, c.Trust)
	case slices.ContainsFunc(existing, func(f Fact) bool { return f.ID == c.ID }):
		return fmt.Errorf("%w: its ID is already a fact's", ErrInvalidCandidate)
	}
	return nil
}

// findTargets returns the facts v names, in its order, after checking that
// their number fits its kind.
func findTargets(existing []Fact, v Verdict) ([]Fact, error) {
	want := map[VerdictKind]func(int) bool{
		VerdictAdd:       func(n int) bool { return n == 0 },
		VerdictReject:    func(n int) bool { return n == 0 },
		VerdictDuplicate: func(n int) bool { return n == 1 },
		VerdictSupersede: func(n int) bool { return n >= 1 },
	}[v.Kind]
	if want == nil {
		return nil, fmt.Errorf("%w: unknown kind %d", ErrInvalidVerdict, v.Kind)
	}
	if !want(len(v.Targets)) {
		return nil, fmt.Errorf("%w: %d targets", ErrInvalidVerdict, len(v.Targets))
	}
	targets := make([]Fact, len(v.Targets))
	for i, id := range v.Targets {
		if slices.Contains(v.Targets[:i], id) {
			return nil, fmt.Errorf("%w: target %x named twice", ErrInvalidVerdict, id)
		}
		j := slices.IndexFunc(existing, func(f Fact) bool { return f.ID == id })
		if j < 0 {
			return nil, fmt.Errorf("%w: target %x is not among the existing facts", ErrInvalidVerdict, id)
		}
		targets[i] = existing[j]
	}
	return targets, nil
}

func insert(c Candidate, status Status) Transition {
	return Transition{Kind: TransitionInsert, FactID: c.ID, NewFact: &Fact{
		ID: c.ID, ChainID: c.ID, Status: status, Trust: c.Trust, ValidFrom: c.ValidFrom, ValidTo: c.ValidTo,
	}}
}

// confirm keeps an active fact as it is and brings an archived one back.
// Any other target cannot be said again: in particular, saying a quarantined
// fact again does not release it, which only a person does. Trust is not
// compared: any source that says a fact again confirms it.
func confirm(target Fact) ([]Transition, error) {
	if target.Status != StatusActive && target.Status != StatusArchived {
		return nil, fmt.Errorf("%w: cannot confirm a %s fact", ErrInvalidVerdict, target.Status)
	}
	return []Transition{{Kind: TransitionConfirm, FactID: target.ID}}, nil
}

// supersede replaces the targets with c. A candidate less trusted than any
// target goes to quarantine instead, and one that starts before a target
// becomes that target's history, leaving every target as it was. Otherwise
// c joins the first target's chain; the other targets, each the active fact
// of a chain of its own, end there and point to c.
func supersede(c Candidate, targets []Fact, now time.Time) ([]Transition, error) {
	for _, t := range targets {
		if !CanTransition(t.Status, StatusSuperseded) {
			return nil, fmt.Errorf("%w: cannot supersede a %s fact", ErrInvalidVerdict, t.Status)
		}
	}
	if slices.ContainsFunc(targets, func(t Fact) bool { return c.Trust.rank() < t.Trust.rank() }) {
		return []Transition{insert(c, StatusQuarantined)}, nil
	}
	later := startsAfter(c, targets)
	if later == nil && c.ValidFrom == nil && c.ValidTo != nil {
		// With no start and a known end, it can only be history of an
		// undated target.
		later = &targets[0]
	}
	if later != nil {
		return []Transition{historical(c, *later)}, nil
	}
	start := c.ValidFrom
	if start == nil {
		start = &now
	}
	tr := insert(c, StatusActive)
	tr.NewFact.ChainID, tr.NewFact.ValidFrom = targets[0].ChainID, start
	out := []Transition{tr}
	for _, t := range targets {
		out = append(out, Transition{
			Kind: TransitionSupersede, FactID: t.ID, SupersededBy: &c.ID, ValidTo: earliest(t.ValidTo, start),
		})
	}
	return out, nil
}

// startsAfter returns the target that starts earliest among those that
// start after c, or nil if none does.
func startsAfter(c Candidate, targets []Fact) *Fact {
	var found *Fact
	for i, t := range targets {
		if t.ValidFrom == nil || c.ValidFrom != nil && !c.ValidFrom.Before(*t.ValidFrom) {
			continue
		}
		if found == nil || t.ValidFrom.Before(*found.ValidFrom) {
			found = &targets[i]
		}
	}
	return found
}

// historical stores c in the chain of the active fact a, already superseded
// by it: its validity ends where a's starts, or earlier if c says so.
func historical(c Candidate, a Fact) Transition {
	return Transition{Kind: TransitionInsertHistorical, FactID: c.ID, NewFact: &Fact{
		ID: c.ID, ChainID: a.ChainID, Status: StatusSuperseded, Trust: c.Trust,
		ValidFrom: c.ValidFrom, ValidTo: earliest(c.ValidTo, a.ValidFrom), SupersededBy: &a.ID,
	}}
}

// earliest returns the earlier of two dates, either of which may be
// missing but not both.
func earliest(a, b *time.Time) *time.Time {
	if a == nil || b != nil && b.Before(*a) {
		return b
	}
	return a
}
