// Package types defines the domain model for W3A onboarding: the
// application record, its state machine, reviewer / vote / review
// surfaces, audit entries, and the enumerated contribution category
// drawn from the founding-roster taxonomy in members/REGISTRY.md.
package types

import (
	"errors"
	"time"
)

// State is the application lifecycle state. The canonical machine:
//
//	SUBMITTED → UNDER_REVIEW → REVIEW_COMPLETE → COMMITTEE_VOTING → APPROVED → ONBOARDING → ACTIVE
//	                                          ↓
//	                                     REJECTED  (terminal)
//	                                     WITHDRAWN (applicant-initiated; terminal)
type State string

const (
	StateSubmitted        State = "SUBMITTED"
	StateUnderReview      State = "UNDER_REVIEW"
	StateReviewComplete   State = "REVIEW_COMPLETE"
	StateCommitteeVoting  State = "COMMITTEE_VOTING"
	StateApproved         State = "APPROVED"
	StateOnboarding       State = "ONBOARDING"
	StateActive           State = "ACTIVE"
	StateRejected         State = "REJECTED"
	StateWithdrawn        State = "WITHDRAWN"
)

// IsTerminal reports whether the state admits no further transitions.
func (s State) IsTerminal() bool {
	switch s {
	case StateActive, StateRejected, StateWithdrawn:
		return true
	}
	return false
}

// Valid reports whether s is one of the enumerated states.
func (s State) Valid() bool {
	switch s {
	case StateSubmitted, StateUnderReview, StateReviewComplete,
		StateCommitteeVoting, StateApproved, StateOnboarding,
		StateActive, StateRejected, StateWithdrawn:
		return true
	}
	return false
}

// ContributionCategory is the canonical taxonomy of W3A member
// contributions. Drawn from the founding roster in
// members/REGISTRY.md: Chain, RegulatedFinancialEntity,
// Infrastructure, Capital.
type ContributionCategory string

const (
	CategoryChain                    ContributionCategory = "Chain"
	CategoryRegulatedFinancialEntity ContributionCategory = "RegulatedFinancialEntity"
	CategoryInfrastructure           ContributionCategory = "Infrastructure"
	CategoryCapital                  ContributionCategory = "Capital"
)

// Valid reports whether c is an enumerated category.
func (c ContributionCategory) Valid() bool {
	switch c {
	case CategoryChain, CategoryRegulatedFinancialEntity,
		CategoryInfrastructure, CategoryCapital:
		return true
	}
	return false
}

// Application is the member-application aggregate root. The sensitive
// payload — entity legal docs, key-person bios, financial attestations
// — is sealed under per-application CEK and stored as opaque ciphertext
// in MaterialCiphertext + MaterialWrappedCEK; the unsealed material
// never persists in the row.
type Application struct {
	ID                   string               `json:"id"`
	EntityName           string               `json:"entity_name"`
	Jurisdiction         string               `json:"jurisdiction"`
	ContributionCategory ContributionCategory `json:"contribution_category"`
	ContactEmail         string               `json:"contact_email"`
	SponsorMemberRef     string               `json:"sponsor_member_ref,omitempty"`
	Summary              string               `json:"summary,omitempty"`
	State                State                `json:"state"`

	// Encrypted material — sealed under a random per-application CEK
	// which is wrapped under the W3A KEK in Hanzo KMS. Fetching the
	// plaintext requires an auditable KMS unwrap call. Never serialised
	// over the wire — handlers expose only metadata.
	MaterialCiphertext  []byte `json:"-"`
	MaterialWrappedCEK  []byte `json:"-"`
	MaterialAAD         []byte `json:"-"`
	MaterialKeyVersion  int    `json:"-"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Review is one reviewer's written assessment of an application. Two
// distinct reviews are required to advance from UNDER_REVIEW to
// REVIEW_COMPLETE.
type Review struct {
	ID             string    `json:"id"`
	ApplicationID  string    `json:"application_id"`
	ReviewerID     string    `json:"reviewer_id"`
	Recommendation string    `json:"recommendation"` // "approve" | "reject" | "discuss"
	Rationale      string    `json:"rationale"`
	CreatedAt      time.Time `json:"created_at"`
}

// VoteChoice is the ballot value cast by a committee member.
type VoteChoice string

const (
	VoteApprove VoteChoice = "approve"
	VoteReject  VoteChoice = "reject"
	VoteAbstain VoteChoice = "abstain"
)

// Valid reports whether v is an enumerated choice.
func (v VoteChoice) Valid() bool {
	switch v {
	case VoteApprove, VoteReject, VoteAbstain:
		return true
	}
	return false
}

// Vote is one committee member's ballot on an application.
type Vote struct {
	ID            string     `json:"id"`
	ApplicationID string     `json:"application_id"`
	ReviewerID    string     `json:"reviewer_id"`
	Choice        VoteChoice `json:"choice"`
	Rationale     string     `json:"rationale"`
	CreatedAt     time.Time  `json:"created_at"`
}

// AuditEntry is one row of the immutable append-only audit log. Every
// state transition, every reviewer action, every committee vote, every
// KMS unwrap call writes one.
type AuditEntry struct {
	ID            string    `json:"id"`
	ApplicationID string    `json:"application_id"`
	Actor         string    `json:"actor"`     // subject ID from JWT
	ActorRole     string    `json:"actor_role"` // "applicant" | "reviewer" | "system"
	Action        string    `json:"action"`    // "submit" | "review" | "vote" | "transition" | "withdraw" | "kms.unwrap"
	PrevState     State     `json:"prev_state,omitempty"`
	NextState     State     `json:"next_state,omitempty"`
	Rationale     string    `json:"rationale,omitempty"`
	Metadata      string    `json:"metadata,omitempty"` // JSON blob, free-form
	CreatedAt     time.Time `json:"created_at"`
}

// Reviewer is a person (member of the GC + Coordination Committee)
// authorised to review and vote. Identity comes from the IAM JWT
// subject claim; this record exists locally for join-time enrichment.
type Reviewer struct {
	ID          string    `json:"id"`           // subject claim
	DisplayName string    `json:"display_name"`
	Email       string    `json:"email"`
	IsCommittee bool      `json:"is_committee"` // can cast votes
	GCOverride  bool      `json:"gc_override"`  // can drive transition endpoint
	CreatedAt   time.Time `json:"created_at"`
}

// WebhookSubscription is a member-sponsor's outbound delivery target
// for state-change events on applications they sponsor.
type WebhookSubscription struct {
	ID                string    `json:"id"`
	SponsorMemberRef  string    `json:"sponsor_member_ref"`
	URL               string    `json:"url"`
	Secret            string    `json:"-"` // HMAC signing secret
	CreatedAt         time.Time `json:"created_at"`
}

// Common errors surfaced by the store layer.
var (
	ErrNotFound      = errors.New("not found")
	ErrAlreadyExists = errors.New("already exists")
)
