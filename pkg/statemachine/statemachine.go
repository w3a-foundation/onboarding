// Package statemachine encodes the W3A onboarding lifecycle as an
// explicit transition table. The machine is small enough (nine states,
// twelve edges) that the entire transition set lives in one map; the
// table is the source-of-truth and the only place transitions are
// approved.
package statemachine

import (
	"errors"
	"fmt"

	"github.com/w3a/onboarding/pkg/types"
)

// Transition is one allowed edge in the lifecycle.
type Transition struct {
	From   types.State
	To     types.State
	Reason string
}

// transitions enumerates every legal edge in the machine. Order is
// canonical (SUBMITTED → … → ACTIVE first, terminal-exits last) so a
// reader follows the happy path top-to-bottom.
var transitions = []Transition{
	{From: types.StateSubmitted, To: types.StateUnderReview, Reason: "intake.accepted"},
	{From: types.StateUnderReview, To: types.StateReviewComplete, Reason: "reviews.quorum"},
	{From: types.StateReviewComplete, To: types.StateCommitteeVoting, Reason: "committee.opened"},
	{From: types.StateCommitteeVoting, To: types.StateApproved, Reason: "vote.approved"},
	{From: types.StateApproved, To: types.StateOnboarding, Reason: "approval.acked"},
	{From: types.StateOnboarding, To: types.StateActive, Reason: "onboarding.complete"},

	// Rejection path — open from any non-terminal pre-active state.
	{From: types.StateUnderReview, To: types.StateRejected, Reason: "intake.rejected"},
	{From: types.StateReviewComplete, To: types.StateRejected, Reason: "reviews.rejected"},
	{From: types.StateCommitteeVoting, To: types.StateRejected, Reason: "vote.rejected"},

	// Withdrawal path — open to the applicant pre-ACTIVE.
	{From: types.StateSubmitted, To: types.StateWithdrawn, Reason: "applicant.withdrew"},
	{From: types.StateUnderReview, To: types.StateWithdrawn, Reason: "applicant.withdrew"},
	{From: types.StateReviewComplete, To: types.StateWithdrawn, Reason: "applicant.withdrew"},
	{From: types.StateCommitteeVoting, To: types.StateWithdrawn, Reason: "applicant.withdrew"},
}

// Count returns the number of enumerated transitions. Exposed for
// startup-banner / test-assertion use.
func Count() int { return len(transitions) }

// All returns a defensive copy of the enumerated transition table.
func All() []Transition {
	out := make([]Transition, len(transitions))
	copy(out, transitions)
	return out
}

// ErrInvalidTransition is returned for any transition not in the table.
var ErrInvalidTransition = errors.New("invalid transition")

// CanTransition reports whether the edge from→to is enumerated.
func CanTransition(from, to types.State) bool {
	for _, t := range transitions {
		if t.From == from && t.To == to {
			return true
		}
	}
	return false
}

// Validate guards a transition. Returns ErrInvalidTransition wrapped
// with the from/to pair when the edge is not in the table, or when
// either state is unknown, or when from is terminal.
func Validate(from, to types.State) error {
	if !from.Valid() {
		return fmt.Errorf("%w: unknown from-state %q", ErrInvalidTransition, from)
	}
	if !to.Valid() {
		return fmt.Errorf("%w: unknown to-state %q", ErrInvalidTransition, to)
	}
	if from.IsTerminal() {
		return fmt.Errorf("%w: %q is terminal", ErrInvalidTransition, from)
	}
	if from == to {
		return fmt.Errorf("%w: identity transition %q→%q", ErrInvalidTransition, from, to)
	}
	if !CanTransition(from, to) {
		return fmt.Errorf("%w: %q→%q not allowed", ErrInvalidTransition, from, to)
	}
	return nil
}

// ReviewQuorum is the number of distinct reviewer assessments required
// to advance from UNDER_REVIEW to REVIEW_COMPLETE.
const ReviewQuorum = 2

// VoteQuorum is the number of committee votes required to close a
// COMMITTEE_VOTING decision. Once reached, the majority direction
// drives APPROVED vs REJECTED.
const VoteQuorum = 3

// VoteOutcome tallies a slate of cast ballots and reports the
// resulting terminal-decision state, or zero if quorum not yet met.
// Abstentions count toward quorum but not toward direction; ties on
// direction (rare; equal approve and reject) hold the application in
// COMMITTEE_VOTING until the next ballot.
func VoteOutcome(votes []types.VoteChoice) (types.State, bool) {
	if len(votes) < VoteQuorum {
		return "", false
	}
	var approve, reject int
	for _, v := range votes {
		switch v {
		case types.VoteApprove:
			approve++
		case types.VoteReject:
			reject++
		}
	}
	switch {
	case approve > reject:
		return types.StateApproved, true
	case reject > approve:
		return types.StateRejected, true
	default:
		// Tie — quorum met but no direction. Stay in voting.
		return "", false
	}
}
