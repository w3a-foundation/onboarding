// Package audit is the immutable append-only audit log for W3A
// onboarding. Every state transition, every reviewer review, every
// committee vote, every KMS unwrap call writes one row. The Writer
// surface is intentionally narrow — handlers pass already-shaped
// AuditEntry values; the Writer only stamps an ID + timestamp and
// hands off to the Store.
package audit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/w3a/onboarding/pkg/store"
	"github.com/w3a/onboarding/pkg/types"
)

// Action names — these are the only values the system writes. Free-
// form actions surface as bugs in audit grep, so callers MUST use one
// of these constants.
const (
	ActionSubmit     = "submit"
	ActionReview     = "review"
	ActionVote       = "vote"
	ActionTransition = "transition"
	ActionWithdraw   = "withdraw"
	ActionApprove    = "approve"
	ActionReject     = "reject"
	ActionOnboard    = "onboard"
	ActionActivate   = "activate"
	ActionKMSUnwrap  = "kms.unwrap"
	ActionWebhookReg = "webhook.register"
	ActionWebhookFire = "webhook.fire"
)

// Role names — the actor's authorisation tier.
const (
	RoleApplicant = "applicant"
	RoleReviewer  = "reviewer"
	RoleSystem    = "system"
)

// Writer wraps a Store with timestamping + ID generation. Construct
// once per service; share the value (it's goroutine-safe by virtue of
// holding only a Store reference).
type Writer struct {
	store store.Store
}

// New returns a Writer bound to the given store.
func New(s store.Store) *Writer {
	return &Writer{store: s}
}

// Write appends one entry. If e.ID is empty, a 16-byte hex ID is
// generated; if e.CreatedAt is zero, time.Now().UTC() is stamped.
// Returns the appended entry's ID for caller logging.
func (w *Writer) Write(ctx context.Context, e *types.AuditEntry) (string, error) {
	if w == nil || w.store == nil {
		return "", errors.New("audit: writer not initialised")
	}
	if e == nil {
		return "", errors.New("audit: nil entry")
	}
	if e.Action == "" {
		return "", errors.New("audit: action required")
	}
	if e.ApplicationID == "" {
		return "", errors.New("audit: application_id required")
	}
	if e.Actor == "" {
		return "", errors.New("audit: actor required")
	}
	if e.ID == "" {
		id, err := genID()
		if err != nil {
			return "", fmt.Errorf("audit: gen id: %w", err)
		}
		e.ID = id
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}
	if err := w.store.AppendAudit(ctx, e); err != nil {
		return "", fmt.Errorf("audit: append: %w", err)
	}
	return e.ID, nil
}

// List returns every audit entry for the given application in
// chronological order.
func (w *Writer) List(ctx context.Context, applicationID string) ([]*types.AuditEntry, error) {
	if applicationID == "" {
		return nil, errors.New("audit: application_id required")
	}
	return w.store.ListAudit(ctx, applicationID)
}

// genID returns a 32-character random hex string suitable as a row ID.
func genID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// GenID is the package-exported convenience: a 32-character random
// hex id, or a timestamp-derived fallback if /dev/urandom is dead
// (which would fail the audit Write call anyway). Shared with the
// handlers package so every persisted row uses the same id shape.
func GenID() string {
	id, err := genID()
	if err != nil {
		return fmt.Sprintf("ts-%d", time.Now().UTC().UnixNano())
	}
	return id
}
