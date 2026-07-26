package handlers

import (
	"errors"
	"time"

	"github.com/zap-proto/zip"

	"github.com/w3a/onboarding/pkg/audit"
	"github.com/w3a/onboarding/pkg/statemachine"
	"github.com/w3a/onboarding/pkg/types"
)

// reviewRequest is the body of POST /v1/onboarding/applications/:id/review.
type reviewRequest struct {
	Recommendation string `json:"recommendation"`
	Rationale      string `json:"rationale"`
}

// submitReview persists one reviewer assessment. If two distinct
// reviewers have submitted, the application advances UNDER_REVIEW →
// REVIEW_COMPLETE and then immediately to COMMITTEE_VOTING (the
// machine treats the open of voting as automatic once reviews close).
func (d *Deps) submitReview(c *zip.Ctx) error {
	claims, err := d.mustReviewer(c)
	if err != nil {
		return err
	}
	id := c.Param("id")
	var req reviewRequest
	if err := c.Bind(&req); err != nil {
		return err
	}
	switch req.Recommendation {
	case "approve", "reject", "discuss":
	default:
		return zip.ErrBadRequest("recommendation must be one of approve | reject | discuss")
	}

	app, err := d.Store.GetApplication(c.Context(), id)
	if err != nil {
		return notFoundOrInternal(err, "application")
	}
	if app.State != types.StateSubmitted && app.State != types.StateUnderReview {
		return zip.ErrConflict("application not in review-eligible state: " + string(app.State))
	}

	// If the application is still SUBMITTED, the first review opens it.
	if app.State == types.StateSubmitted {
		if err := d.applyTransition(c.Context(), app, types.StateUnderReview,
			claims.Subject, audit.RoleReviewer, audit.ActionTransition, "intake.accepted"); err != nil {
			return err
		}
	}

	review := &types.Review{
		ID:             audit.GenID(),
		ApplicationID:  id,
		ReviewerID:     claims.Subject,
		Recommendation: req.Recommendation,
		Rationale:      req.Rationale,
		CreatedAt:      time.Now().UTC(),
	}
	if err := d.Store.CreateReview(c.Context(), review); err != nil {
		if errors.Is(err, types.ErrAlreadyExists) {
			return zip.ErrConflict("reviewer already submitted a review for this application")
		}
		return zip.ErrInternal("create review: " + err.Error())
	}

	if err := d.writeAudit(c.Context(), &types.AuditEntry{
		ApplicationID: id,
		Actor:         claims.Subject,
		ActorRole:     audit.RoleReviewer,
		Action:        audit.ActionReview,
		PrevState:     app.State,
		NextState:     app.State,
		Rationale:     req.Recommendation + ": " + req.Rationale,
	}); err != nil {
		return err
	}

	// If we hit quorum, advance UNDER_REVIEW → REVIEW_COMPLETE →
	// COMMITTEE_VOTING in one transaction. The state machine accepts
	// these as adjacent edges; we apply them serially.
	reviews, err := d.Store.ListReviews(c.Context(), id)
	if err != nil {
		return zip.ErrInternal("list reviews: " + err.Error())
	}
	if len(reviews) >= statemachine.ReviewQuorum && app.State == types.StateUnderReview {
		if err := d.applyTransition(c.Context(), app, types.StateReviewComplete,
			"system", audit.RoleSystem, audit.ActionTransition, "reviews.quorum"); err != nil {
			return err
		}
		if err := d.applyTransition(c.Context(), app, types.StateCommitteeVoting,
			"system", audit.RoleSystem, audit.ActionTransition, "committee.opened"); err != nil {
			return err
		}
	}

	return c.JSON(201, map[string]any{
		"review_id": review.ID,
		"state":     app.State,
	})
}
