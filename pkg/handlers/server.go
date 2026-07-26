// Package handlers wires the W3A onboarding HTTP API on top of ZIP.
// Routes are organised by resource: applications.go, reviews.go,
// votes.go, webhooks.go, health.go. Every authenticated handler
// extracts an *auth.Claims via mustAuth or mustReviewer; every
// state-changing handler writes an audit row before returning.
package handlers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zap-proto/zip"
	"github.com/zap-proto/zip/middleware"

	"github.com/w3a/onboarding/pkg/audit"
	"github.com/w3a/onboarding/pkg/auth"
	"github.com/w3a/onboarding/pkg/kms"
	"github.com/w3a/onboarding/pkg/statemachine"
	"github.com/w3a/onboarding/pkg/store"
	"github.com/w3a/onboarding/pkg/types"
	"github.com/w3a/onboarding/pkg/webhook"
)

// Deps is the dependency bundle passed to Register. Holding these on
// a single struct keeps the wiring in cmd/onboardingd/main.go a
// one-line app.Use + Register call.
type Deps struct {
	Store      store.Store
	Auth       *auth.Verifier
	Sealer     *kms.Sealer
	Audit      *audit.Writer
	Webhook    *webhook.Dispatcher
	SubmitHMAC []byte // HMAC for unauthenticated submit spam-deterrence
}

// Register mounts every route under /v1/onboarding/. Pass the result
// of zip.New(...) as app.
func Register(app *zip.App, deps Deps) error {
	if deps.Store == nil || deps.Auth == nil || deps.Sealer == nil || deps.Audit == nil || deps.Webhook == nil {
		return errors.New("handlers: incomplete deps")
	}
	if len(deps.SubmitHMAC) < 32 {
		return errors.New("handlers: SubmitHMAC must be at least 32 bytes")
	}

	// Generic middleware on every route.
	app.Use(middleware.Recover(), middleware.RequestID())

	app.Get("/v1/onboarding/health", deps.health)
	app.Get("/v1/onboarding/ready", deps.ready)

	g := app.Group("/v1/onboarding")
	g.Post("/applications", deps.submit)
	g.Get("/applications/:id", deps.getApplication)
	g.Post("/applications/:id/withdraw", deps.withdraw)
	g.Get("/applications", deps.listApplications)
	g.Post("/applications/:id/review", deps.submitReview)
	g.Post("/applications/:id/vote", deps.submitVote)
	g.Post("/applications/:id/transition", deps.manualTransition)
	g.Get("/applications/:id/audit-log", deps.auditLog)
	g.Post("/webhooks/state-change", deps.registerWebhook)
	return nil
}

// ---- auth helpers --------------------------------------------------

// mustAuth pulls the bearer from the Authorization header, verifies
// it, and returns the Claims. Returns a 401 HTTPError on any failure.
func (d *Deps) mustAuth(c *zip.Ctx) (*auth.Claims, error) {
	h := c.Header("Authorization")
	if h == "" {
		return nil, zip.ErrUnauthorized("missing Authorization header")
	}
	claims, err := d.Auth.Verify(h)
	if err != nil {
		return nil, zip.ErrUnauthorized("invalid bearer: " + err.Error())
	}
	return claims, nil
}

// mustReviewer requires a reviewer-tier token.
func (d *Deps) mustReviewer(c *zip.Ctx) (*auth.Claims, error) {
	claims, err := d.mustAuth(c)
	if err != nil {
		return nil, err
	}
	if claims.Tier != auth.TierReviewer {
		return nil, zip.ErrForbidden("reviewer-tier token required")
	}
	return claims, nil
}

// mustApplicantOrReviewer accepts either tier but locks applicant-
// tier callers to their own application id.
func (d *Deps) mustApplicantOrReviewer(c *zip.Ctx, applicationID string) (*auth.Claims, error) {
	claims, err := d.mustAuth(c)
	if err != nil {
		return nil, err
	}
	if claims.Tier == auth.TierApplicant && claims.ApplicationID != applicationID {
		return nil, zip.ErrForbidden("applicant token does not match application id")
	}
	return claims, nil
}

// ---- audit helper --------------------------------------------------

// writeAudit appends an audit entry, returning a 500 HTTPError on
// store failure. Always called inside the same handler that mutated
// state — so a missed audit is a bug, not a race.
func (d *Deps) writeAudit(ctx context.Context, e *types.AuditEntry) error {
	if _, err := d.Audit.Write(ctx, e); err != nil {
		return zip.ErrInternal("audit write failed: " + err.Error())
	}
	return nil
}

// ---- generic helpers ----------------------------------------------

// newID returns a 16-byte hex id suitable as a primary key.
func newID() string {
	return audit.GenID()
}

// normaliseEmail lower-cases and trims an email for storage.
func normaliseEmail(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// fireWebhookAsync sends a state-change event to every subscriber for
// the application's sponsor. Best-effort; failures are audited.
func (d *Deps) fireWebhookAsync(parent context.Context, app *types.Application, prev, next types.State, actor, rationale string) {
	if app.SponsorMemberRef == "" {
		return
	}
	// Detach from request ctx so a client disconnect doesn't cancel
	// in-flight deliveries; bound the outbound work at 60s.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	go func() {
		defer cancel()
		subs, err := d.Store.ListWebhooksForSponsor(ctx, app.SponsorMemberRef)
		if err != nil {
			return
		}
		evt := webhook.Event{
			EventID:       newID(),
			ApplicationID: app.ID,
			SponsorRef:    app.SponsorMemberRef,
			PrevState:     string(prev),
			NextState:     string(next),
			Actor:         actor,
			Rationale:     rationale,
			OccurredAt:    time.Now().UTC(),
		}
		for _, s := range subs {
			_ = d.Webhook.Send(ctx, webhook.Delivery{URL: s.URL, Secret: s.Secret, Event: evt})
		}
	}()
}

// applyTransition validates the transition, persists the new state,
// audits the action, and fires outbound webhooks. Returns the
// HTTPError to surface to the caller on failure.
func (d *Deps) applyTransition(ctx context.Context, app *types.Application, next types.State, actor, role, action, rationale string) error {
	if err := statemachine.Validate(app.State, next); err != nil {
		return zip.ErrConflict(err.Error())
	}
	prev := app.State
	if err := d.Store.UpdateApplicationState(ctx, app.ID, next); err != nil {
		return zip.ErrInternal("state update: " + err.Error())
	}
	if err := d.writeAudit(ctx, &types.AuditEntry{
		ApplicationID: app.ID,
		Actor:         actor,
		ActorRole:     role,
		Action:        action,
		PrevState:     prev,
		NextState:     next,
		Rationale:     rationale,
	}); err != nil {
		return err
	}
	app.State = next
	d.fireWebhookAsync(ctx, app, prev, next, actor, rationale)
	return nil
}

// notFoundOrInternal maps a store error to the right HTTPError.
func notFoundOrInternal(err error, what string) error {
	if errors.Is(err, types.ErrNotFound) {
		return zip.ErrNotFound(what + " not found")
	}
	return zip.ErrInternal(fmt.Sprintf("%s: %v", what, err))
}
