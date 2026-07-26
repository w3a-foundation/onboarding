package handlers

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zap-proto/zip"

	"github.com/w3a/onboarding/pkg/audit"
	"github.com/w3a/onboarding/pkg/auth"
	"github.com/w3a/onboarding/pkg/statemachine"
	"github.com/w3a/onboarding/pkg/store"
	"github.com/w3a/onboarding/pkg/types"
)

// submitRequest is the public submission payload. Material is the
// raw bytes of the entity's bundle (legal docs, key-person bios,
// financial attestations) — opaque from our perspective. Signature
// is the lowercase hex HMAC-SHA256 of the canonical payload under
// the service's pre-shared submit HMAC, used purely to deter spam
// (it is NOT identity; the applicant identity is established by the
// applicant-tier JWT issued in the response).
type submitRequest struct {
	EntityName           string                     `json:"entity_name"`
	Jurisdiction         string                     `json:"jurisdiction"`
	ContributionCategory types.ContributionCategory `json:"contribution_category"`
	ContactEmail         string                     `json:"contact_email"`
	SponsorMemberRef     string                     `json:"sponsor_member_ref"`
	Summary              string                     `json:"summary"`
	Material             []byte                     `json:"material"`
	Signature            string                     `json:"signature"`
}

type submitResponse struct {
	ApplicationID  string `json:"application_id"`
	State          string `json:"state"`
	ApplicantToken string `json:"applicant_token"`
}

// submit is the public submission endpoint. Unauthenticated; expects
// an HMAC over the canonical payload to deter spam. On success
// returns the new application id, current state, and a long-lived
// applicant-tier JWT the entity can use to poll their own status.
func (d *Deps) submit(c *zip.Ctx) error {
	var req submitRequest
	if err := c.Bind(&req); err != nil {
		return err
	}
	if req.EntityName == "" || req.Jurisdiction == "" || req.ContactEmail == "" {
		return zip.ErrBadRequest("entity_name, jurisdiction, contact_email are required")
	}
	if !req.ContributionCategory.Valid() {
		return zip.ErrBadRequest("contribution_category must be one of Chain | RegulatedFinancialEntity | Infrastructure | Capital")
	}
	if len(req.Material) == 0 {
		return zip.ErrBadRequest("material is required")
	}
	if !verifySubmitHMAC(d.SubmitHMAC, &req) {
		return zip.ErrUnauthorized("invalid submit signature")
	}

	id := audit.GenID()
	aad := buildAAD(id, "applications", "material")
	envelope, err := d.Sealer.Seal(c.Context(), req.Material, aad)
	if err != nil {
		return zip.ErrInternal("seal material: " + err.Error())
	}

	now := time.Now().UTC()
	app := &types.Application{
		ID:                   id,
		EntityName:           strings.TrimSpace(req.EntityName),
		Jurisdiction:         strings.TrimSpace(req.Jurisdiction),
		ContributionCategory: req.ContributionCategory,
		ContactEmail:         normaliseEmail(req.ContactEmail),
		SponsorMemberRef:     strings.TrimSpace(req.SponsorMemberRef),
		Summary:              strings.TrimSpace(req.Summary),
		State:                types.StateSubmitted,
		MaterialCiphertext:   envelope.Ciphertext,
		MaterialWrappedCEK:   envelope.WrappedCEK,
		MaterialAAD:          envelope.AAD,
		MaterialKeyVersion:   envelope.KeyVersion,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	if err := d.Store.CreateApplication(c.Context(), app); err != nil {
		if errors.Is(err, types.ErrAlreadyExists) {
			return zip.ErrConflict("application id collision; retry")
		}
		return zip.ErrInternal("create: " + err.Error())
	}

	if err := d.writeAudit(c.Context(), &types.AuditEntry{
		ApplicationID: app.ID,
		Actor:         "applicant:" + app.ID,
		ActorRole:     audit.RoleApplicant,
		Action:        audit.ActionSubmit,
		NextState:     types.StateSubmitted,
		Rationale:     "intake.submitted",
	}); err != nil {
		return err
	}

	token, err := d.Auth.IssueApplicant(app.ID, app.ContactEmail)
	if err != nil {
		return zip.ErrInternal("issue applicant token: " + err.Error())
	}

	return c.JSON(201, submitResponse{
		ApplicationID:  app.ID,
		State:          string(app.State),
		ApplicantToken: token,
	})
}

// applicationDTO is the public-facing shape of an Application — the
// sealed material is never exposed; only its presence is signalled.
type applicationDTO struct {
	ID                   string `json:"id"`
	EntityName           string `json:"entity_name"`
	Jurisdiction         string `json:"jurisdiction"`
	ContributionCategory string `json:"contribution_category"`
	ContactEmail         string `json:"contact_email"`
	SponsorMemberRef     string `json:"sponsor_member_ref,omitempty"`
	Summary              string `json:"summary,omitempty"`
	State                string `json:"state"`
	MaterialPresent      bool   `json:"material_present"`
	MaterialKeyVersion   int    `json:"material_key_version"`
	CreatedAt            string `json:"created_at"`
	UpdatedAt            string `json:"updated_at"`
}

func toDTO(a *types.Application) applicationDTO {
	return applicationDTO{
		ID:                   a.ID,
		EntityName:           a.EntityName,
		Jurisdiction:         a.Jurisdiction,
		ContributionCategory: string(a.ContributionCategory),
		ContactEmail:         a.ContactEmail,
		SponsorMemberRef:     a.SponsorMemberRef,
		Summary:              a.Summary,
		State:                string(a.State),
		MaterialPresent:      len(a.MaterialCiphertext) > 0,
		MaterialKeyVersion:   a.MaterialKeyVersion,
		CreatedAt:            a.CreatedAt.Format(time.RFC3339Nano),
		UpdatedAt:            a.UpdatedAt.Format(time.RFC3339Nano),
	}
}

// getApplication returns one application. Applicants see only their
// own; reviewers see any.
func (d *Deps) getApplication(c *zip.Ctx) error {
	id := c.Param("id")
	if _, err := d.mustApplicantOrReviewer(c, id); err != nil {
		return err
	}
	app, err := d.Store.GetApplication(c.Context(), id)
	if err != nil {
		return notFoundOrInternal(err, "application")
	}
	return c.JSON(200, toDTO(app))
}

// withdraw is the applicant-initiated terminal exit.
func (d *Deps) withdraw(c *zip.Ctx) error {
	id := c.Param("id")
	claims, err := d.mustApplicantOrReviewer(c, id)
	if err != nil {
		return err
	}
	// Only applicants can withdraw their own application.
	if claims.Tier != auth.TierApplicant {
		return zip.ErrForbidden("only the applicant may withdraw")
	}
	app, err := d.Store.GetApplication(c.Context(), id)
	if err != nil {
		return notFoundOrInternal(err, "application")
	}
	if err := d.applyTransition(c.Context(), app, types.StateWithdrawn,
		claims.Subject, audit.RoleApplicant, audit.ActionWithdraw, "applicant.withdrew"); err != nil {
		return err
	}
	return c.JSON(200, toDTO(app))
}

// listApplications is the reviewer-only catalogue.
type listQuery struct {
	State                string `query:"state"`
	Jurisdiction         string `query:"jurisdiction"`
	ContributionCategory string `query:"contribution_category"`
	Limit                int    `query:"limit"`
	Offset               int    `query:"offset"`
}

func (d *Deps) listApplications(c *zip.Ctx) error {
	if _, err := d.mustReviewer(c); err != nil {
		return err
	}
	var q listQuery
	if err := c.BindQuery(&q); err != nil {
		return err
	}
	filter := store.ApplicationFilter{
		State:                types.State(q.State),
		Jurisdiction:         q.Jurisdiction,
		ContributionCategory: types.ContributionCategory(q.ContributionCategory),
		Limit:                q.Limit,
		Offset:               q.Offset,
	}
	apps, err := d.Store.ListApplications(c.Context(), filter)
	if err != nil {
		return zip.ErrInternal("list: " + err.Error())
	}
	out := make([]applicationDTO, 0, len(apps))
	for _, a := range apps {
		out = append(out, toDTO(a))
	}
	return c.JSON(200, map[string]any{
		"items": out,
		"count": len(out),
	})
}

// manualTransition is the GC override path. Requires the gc_override
// claim on the reviewer token.
type transitionRequest struct {
	Next      string `json:"next"`
	Rationale string `json:"rationale"`
}

func (d *Deps) manualTransition(c *zip.Ctx) error {
	claims, err := d.mustReviewer(c)
	if err != nil {
		return err
	}
	if !claims.GCOverride {
		return zip.ErrForbidden("gc_override claim required")
	}
	id := c.Param("id")
	var req transitionRequest
	if err := c.Bind(&req); err != nil {
		return err
	}
	next := types.State(req.Next)
	if !next.Valid() {
		return zip.ErrBadRequest("unknown next state")
	}
	app, err := d.Store.GetApplication(c.Context(), id)
	if err != nil {
		return notFoundOrInternal(err, "application")
	}
	if !statemachine.CanTransition(app.State, next) {
		return zip.ErrConflict(fmt.Sprintf("transition %s → %s not allowed", app.State, next))
	}
	if err := d.applyTransition(c.Context(), app, next, claims.Subject, audit.RoleReviewer,
		audit.ActionTransition, req.Rationale); err != nil {
		return err
	}
	return c.JSON(200, toDTO(app))
}

// auditLog returns the full audit history for one application.
// Reviewers see any; applicants see only their own.
func (d *Deps) auditLog(c *zip.Ctx) error {
	id := c.Param("id")
	if _, err := d.mustApplicantOrReviewer(c, id); err != nil {
		return err
	}
	entries, err := d.Audit.List(c.Context(), id)
	if err != nil {
		return zip.ErrInternal("list audit: " + err.Error())
	}
	return c.JSON(200, map[string]any{
		"items": entries,
		"count": len(entries),
	})
}

// buildAAD returns the additional-authenticated-data bound into the
// envelope. Tying tenant + table + field + row id into AAD means an
// envelope copied between rows fails decryption.
func buildAAD(rowID, table, field string) []byte {
	return []byte(fmt.Sprintf("w3a-onboarding|%s|%s|%s", table, field, rowID))
}

// verifySubmitHMAC checks the HMAC signature on a submit payload.
// Canonical input is the concatenation of immutable fields. The
// signature deters scripted spam — it is NOT identity.
func verifySubmitHMAC(secret []byte, req *submitRequest) bool {
	canonical := strings.Join([]string{
		strings.TrimSpace(req.EntityName),
		strings.TrimSpace(req.Jurisdiction),
		string(req.ContributionCategory),
		strings.TrimSpace(req.ContactEmail),
		strings.TrimSpace(req.SponsorMemberRef),
	}, "\n")
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(canonical))
	mac.Write([]byte("\n"))
	mac.Write(req.Material)
	expected := hex.EncodeToString(mac.Sum(nil))
	sig := strings.TrimSpace(req.Signature)
	return hmac.Equal([]byte(expected), []byte(sig))
}

// SubmitHMACSignature is exported for use by clients / tests. Given
// the same canonical input the service uses, returns the hex HMAC.
func SubmitHMACSignature(secret []byte, entityName, jurisdiction string, category types.ContributionCategory, contactEmail, sponsor string, material []byte) string {
	canonical := strings.Join([]string{
		strings.TrimSpace(entityName),
		strings.TrimSpace(jurisdiction),
		string(category),
		strings.TrimSpace(contactEmail),
		strings.TrimSpace(sponsor),
	}, "\n")
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(canonical))
	mac.Write([]byte("\n"))
	mac.Write(material)
	return hex.EncodeToString(mac.Sum(nil))
}
