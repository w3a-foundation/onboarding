package handlers

import (
	"errors"
	"time"

	"github.com/zap-proto/zip"

	"github.com/w3a/onboarding/pkg/audit"
	"github.com/w3a/onboarding/pkg/statemachine"
	"github.com/w3a/onboarding/pkg/types"
)

// voteRequest is the body of POST /v1/onboarding/applications/:id/vote.
type voteRequest struct {
	Choice    string `json:"choice"`
	Rationale string `json:"rationale"`
}

// submitVote records a committee ballot. Once quorum is reached the
// machine resolves the outcome (APPROVED on more approves, REJECTED
// on more rejects, ambiguous-tie stays in voting). On APPROVED the
// machine immediately advances APPROVED → ONBOARDING; activation to
// ACTIVE is a separate manual transition (typically driven by the GC
// once the substrate-licensing paperwork is countersigned).
func (d *Deps) submitVote(c *zip.Ctx) error {
	claims, err := d.mustReviewer(c)
	if err != nil {
		return err
	}
	if !claims.IsCommittee {
		return zip.ErrForbidden("is_committee claim required")
	}
	id := c.Param("id")
	var req voteRequest
	if err := c.Bind(&req); err != nil {
		return err
	}
	choice := types.VoteChoice(req.Choice)
	if !choice.Valid() {
		return zip.ErrBadRequest("choice must be one of approve | reject | abstain")
	}

	app, err := d.Store.GetApplication(c.Context(), id)
	if err != nil {
		return notFoundOrInternal(err, "application")
	}
	if app.State != types.StateCommitteeVoting {
		return zip.ErrConflict("application not in voting state: " + string(app.State))
	}

	vote := &types.Vote{
		ID:            audit.GenID(),
		ApplicationID: id,
		ReviewerID:    claims.Subject,
		Choice:        choice,
		Rationale:     req.Rationale,
		CreatedAt:     time.Now().UTC(),
	}
	if err := d.Store.CreateVote(c.Context(), vote); err != nil {
		if errors.Is(err, types.ErrAlreadyExists) {
			return zip.ErrConflict("committee member already voted")
		}
		return zip.ErrInternal("create vote: " + err.Error())
	}

	if err := d.writeAudit(c.Context(), &types.AuditEntry{
		ApplicationID: id,
		Actor:         claims.Subject,
		ActorRole:     audit.RoleReviewer,
		Action:        audit.ActionVote,
		PrevState:     app.State,
		NextState:     app.State,
		Rationale:     string(choice) + ": " + req.Rationale,
	}); err != nil {
		return err
	}

	// Tally and (maybe) close.
	votes, err := d.Store.ListVotes(c.Context(), id)
	if err != nil {
		return zip.ErrInternal("list votes: " + err.Error())
	}
	tally := make([]types.VoteChoice, len(votes))
	for i, v := range votes {
		tally[i] = v.Choice
	}
	outcome, decided := statemachine.VoteOutcome(tally)
	if decided {
		if err := d.applyTransition(c.Context(), app, outcome,
			"system", audit.RoleSystem, audit.ActionTransition, "vote."+string(outcome)); err != nil {
			return err
		}
		// On APPROVED, advance immediately to ONBOARDING. ACTIVE is
		// a separate manual ack.
		if outcome == types.StateApproved {
			if err := d.applyTransition(c.Context(), app, types.StateOnboarding,
				"system", audit.RoleSystem, audit.ActionOnboard, "approval.acked"); err != nil {
				return err
			}
		}
	}

	return c.JSON(201, map[string]any{
		"vote_id": vote.ID,
		"state":   app.State,
	})
}
