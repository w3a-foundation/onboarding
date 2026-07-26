package handlers

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"

	"github.com/zap-proto/zip"

	"github.com/w3a/onboarding/pkg/audit"
	"github.com/w3a/onboarding/pkg/types"
)

// registerWebhookRequest is the body of POST
// /v1/onboarding/webhooks/state-change. The sponsor_member_ref is
// validated against the reviewer's identity later (an admin GC can
// register for any sponsor; non-admins register only for sponsors
// listed in their JWT — for v1 we require GCOverride).
type registerWebhookRequest struct {
	SponsorMemberRef string `json:"sponsor_member_ref"`
	URL              string `json:"url"`
}

type registerWebhookResponse struct {
	ID     string `json:"id"`
	Secret string `json:"secret"`
}

func (d *Deps) registerWebhook(c *zip.Ctx) error {
	claims, err := d.mustReviewer(c)
	if err != nil {
		return err
	}
	if !claims.GCOverride {
		return zip.ErrForbidden("gc_override claim required to register webhooks")
	}
	var req registerWebhookRequest
	if err := c.Bind(&req); err != nil {
		return err
	}
	if req.SponsorMemberRef == "" || req.URL == "" {
		return zip.ErrBadRequest("sponsor_member_ref and url are required")
	}
	if !strings.HasPrefix(req.URL, "https://") {
		return zip.ErrBadRequest("url must be https://")
	}

	secret, err := newWebhookSecret()
	if err != nil {
		return zip.ErrInternal("gen secret: " + err.Error())
	}
	sub := &types.WebhookSubscription{
		ID:               audit.GenID(),
		SponsorMemberRef: req.SponsorMemberRef,
		URL:              req.URL,
		Secret:           secret,
		CreatedAt:        time.Now().UTC(),
	}
	if err := d.Store.CreateWebhook(c.Context(), sub); err != nil {
		return zip.ErrInternal("create webhook: " + err.Error())
	}

	if err := d.writeAudit(c.Context(), &types.AuditEntry{
		ApplicationID: sub.ID, // webhook registration is its own row, keyed by id
		Actor:         claims.Subject,
		ActorRole:     audit.RoleReviewer,
		Action:        audit.ActionWebhookReg,
		Metadata:      "sponsor=" + req.SponsorMemberRef + " url=" + req.URL,
	}); err != nil {
		return err
	}

	return c.JSON(201, registerWebhookResponse{ID: sub.ID, Secret: secret})
}

// newWebhookSecret returns a 32-byte random secret hex-encoded. The
// subscriber stores this and HMAC-verifies every inbound delivery.
func newWebhookSecret() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
