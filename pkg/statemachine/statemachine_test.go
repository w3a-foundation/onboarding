package statemachine_test

import (
	"errors"
	"testing"

	"github.com/w3a/onboarding/pkg/statemachine"
	"github.com/w3a/onboarding/pkg/types"
)

func TestCount(t *testing.T) {
	if got, want := statemachine.Count(), 13; got != want {
		t.Errorf("Count() = %d, want %d", got, want)
	}
}

func TestHappyPath(t *testing.T) {
	path := []types.State{
		types.StateSubmitted,
		types.StateUnderReview,
		types.StateReviewComplete,
		types.StateCommitteeVoting,
		types.StateApproved,
		types.StateOnboarding,
		types.StateActive,
	}
	for i := 0; i+1 < len(path); i++ {
		if err := statemachine.Validate(path[i], path[i+1]); err != nil {
			t.Errorf("happy path %s → %s: %v", path[i], path[i+1], err)
		}
	}
}

func TestRejectFromAnyReviewStage(t *testing.T) {
	from := []types.State{
		types.StateUnderReview,
		types.StateReviewComplete,
		types.StateCommitteeVoting,
	}
	for _, s := range from {
		if err := statemachine.Validate(s, types.StateRejected); err != nil {
			t.Errorf("reject from %s: %v", s, err)
		}
	}
}

func TestWithdrawFromAnyPreActiveState(t *testing.T) {
	from := []types.State{
		types.StateSubmitted,
		types.StateUnderReview,
		types.StateReviewComplete,
		types.StateCommitteeVoting,
	}
	for _, s := range from {
		if err := statemachine.Validate(s, types.StateWithdrawn); err != nil {
			t.Errorf("withdraw from %s: %v", s, err)
		}
	}
}

func TestTerminalIsTerminal(t *testing.T) {
	for _, s := range []types.State{types.StateActive, types.StateRejected, types.StateWithdrawn} {
		err := statemachine.Validate(s, types.StateOnboarding)
		if !errors.Is(err, statemachine.ErrInvalidTransition) {
			t.Errorf("expected ErrInvalidTransition from terminal %s, got %v", s, err)
		}
	}
}

func TestUnknownState(t *testing.T) {
	err := statemachine.Validate(types.State("BOGUS"), types.StateOnboarding)
	if !errors.Is(err, statemachine.ErrInvalidTransition) {
		t.Errorf("expected ErrInvalidTransition from bogus state, got %v", err)
	}
}

func TestNonAdjacentTransitionRejected(t *testing.T) {
	// SUBMITTED can't jump straight to APPROVED.
	err := statemachine.Validate(types.StateSubmitted, types.StateApproved)
	if !errors.Is(err, statemachine.ErrInvalidTransition) {
		t.Errorf("expected ErrInvalidTransition for SUBMITTED→APPROVED, got %v", err)
	}
}

func TestIdentityTransitionRejected(t *testing.T) {
	err := statemachine.Validate(types.StateSubmitted, types.StateSubmitted)
	if !errors.Is(err, statemachine.ErrInvalidTransition) {
		t.Errorf("expected ErrInvalidTransition for identity, got %v", err)
	}
}

func TestVoteOutcomeQuorum(t *testing.T) {
	// Below quorum.
	got, ok := statemachine.VoteOutcome([]types.VoteChoice{types.VoteApprove, types.VoteApprove})
	if ok {
		t.Errorf("expected !ok below quorum, got %s", got)
	}
}

func TestVoteOutcomeApproved(t *testing.T) {
	got, ok := statemachine.VoteOutcome([]types.VoteChoice{
		types.VoteApprove, types.VoteApprove, types.VoteReject,
	})
	if !ok || got != types.StateApproved {
		t.Errorf("expected APPROVED, got %s ok=%v", got, ok)
	}
}

func TestVoteOutcomeRejected(t *testing.T) {
	got, ok := statemachine.VoteOutcome([]types.VoteChoice{
		types.VoteReject, types.VoteReject, types.VoteApprove,
	})
	if !ok || got != types.StateRejected {
		t.Errorf("expected REJECTED, got %s ok=%v", got, ok)
	}
}

func TestVoteOutcomeTieHoldsVoting(t *testing.T) {
	// Two approve, two reject, one abstain — quorum met, direction tied.
	got, ok := statemachine.VoteOutcome([]types.VoteChoice{
		types.VoteApprove, types.VoteApprove,
		types.VoteReject, types.VoteReject,
		types.VoteAbstain,
	})
	if ok {
		t.Errorf("expected !ok on tied direction, got %s", got)
	}
}

func TestCanTransition(t *testing.T) {
	if !statemachine.CanTransition(types.StateApproved, types.StateOnboarding) {
		t.Error("APPROVED → ONBOARDING should be allowed")
	}
	if statemachine.CanTransition(types.StateApproved, types.StateRejected) {
		t.Error("APPROVED → REJECTED should not be allowed")
	}
}
