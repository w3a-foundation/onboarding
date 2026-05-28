package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/w3a/onboarding/pkg/store"
	"github.com/w3a/onboarding/pkg/types"
)

func mkApp(id string) *types.Application {
	now := time.Now().UTC()
	return &types.Application{
		ID:                   id,
		EntityName:           "Atmen Ltd.",
		Jurisdiction:         "UK",
		ContributionCategory: types.CategoryRegulatedFinancialEntity,
		ContactEmail:         "ops@atmen.example",
		SponsorMemberRef:     "W3A-MBR-001",
		Summary:              "UK consumer banking + payments application",
		State:                types.StateSubmitted,
		MaterialCiphertext:   []byte("opaque"),
		MaterialWrappedCEK:   []byte("wrapped"),
		MaterialAAD:          []byte("aad"),
		MaterialKeyVersion:   1,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
}

func runStoreSuite(t *testing.T, s store.Store) {
	t.Helper()
	ctx := context.Background()
	app := mkApp("app-001")

	if err := s.CreateApplication(ctx, app); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.CreateApplication(ctx, app); !errors.Is(err, types.ErrAlreadyExists) {
		t.Errorf("duplicate create expected ErrAlreadyExists, got %v", err)
	}

	got, err := s.GetApplication(ctx, "app-001")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.EntityName != "Atmen Ltd." || got.State != types.StateSubmitted {
		t.Errorf("get round-trip mismatch: %+v", got)
	}
	if string(got.MaterialCiphertext) != "opaque" {
		t.Errorf("material round-trip mismatch: %q", got.MaterialCiphertext)
	}

	if err := s.UpdateApplicationState(ctx, "app-001", types.StateUnderReview); err != nil {
		t.Fatalf("update state: %v", err)
	}
	got, _ = s.GetApplication(ctx, "app-001")
	if got.State != types.StateUnderReview {
		t.Errorf("state not updated: %s", got.State)
	}

	all, err := s.ListApplications(ctx, store.ApplicationFilter{State: types.StateUnderReview})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(all) != 1 || all[0].ID != "app-001" {
		t.Errorf("list mismatch: %+v", all)
	}

	// Wrong state filter — should return empty.
	none, _ := s.ListApplications(ctx, store.ApplicationFilter{State: types.StateApproved})
	if len(none) != 0 {
		t.Errorf("wrong-state filter returned %d rows", len(none))
	}

	// Reviewers.
	rev := &types.Reviewer{ID: "u-1", DisplayName: "GC Member", Email: "gc@w3a.example",
		IsCommittee: true, GCOverride: false, CreatedAt: time.Now().UTC()}
	if err := s.UpsertReviewer(ctx, rev); err != nil {
		t.Fatalf("upsert reviewer: %v", err)
	}
	gotRev, err := s.GetReviewer(ctx, "u-1")
	if err != nil || !gotRev.IsCommittee {
		t.Errorf("reviewer round-trip mismatch: %+v err=%v", gotRev, err)
	}

	// Reviews.
	r := &types.Review{ID: "r-1", ApplicationID: "app-001", ReviewerID: "u-1",
		Recommendation: "approve", Rationale: "looks good", CreatedAt: time.Now().UTC()}
	if err := s.CreateReview(ctx, r); err != nil {
		t.Fatalf("create review: %v", err)
	}
	if err := s.CreateReview(ctx, r); !errors.Is(err, types.ErrAlreadyExists) {
		t.Errorf("duplicate review expected ErrAlreadyExists, got %v", err)
	}
	revs, _ := s.ListReviews(ctx, "app-001")
	if len(revs) != 1 {
		t.Errorf("list reviews = %d, want 1", len(revs))
	}

	// Votes.
	v := &types.Vote{ID: "v-1", ApplicationID: "app-001", ReviewerID: "u-1",
		Choice: types.VoteApprove, Rationale: "yes", CreatedAt: time.Now().UTC()}
	if err := s.CreateVote(ctx, v); err != nil {
		t.Fatalf("create vote: %v", err)
	}
	votes, _ := s.ListVotes(ctx, "app-001")
	if len(votes) != 1 {
		t.Errorf("list votes = %d, want 1", len(votes))
	}

	// Audit.
	e := &types.AuditEntry{ID: "a-1", ApplicationID: "app-001", Actor: "u-1",
		ActorRole: "reviewer", Action: "review", Rationale: "first review",
		CreatedAt: time.Now().UTC()}
	if err := s.AppendAudit(ctx, e); err != nil {
		t.Fatalf("append audit: %v", err)
	}
	entries, _ := s.ListAudit(ctx, "app-001")
	if len(entries) != 1 {
		t.Errorf("list audit = %d, want 1", len(entries))
	}

	// Webhook.
	w := &types.WebhookSubscription{ID: "wh-1", SponsorMemberRef: "W3A-MBR-001",
		URL: "https://example/wh", Secret: "secret", CreatedAt: time.Now().UTC()}
	if err := s.CreateWebhook(ctx, w); err != nil {
		t.Fatalf("create webhook: %v", err)
	}
	whs, _ := s.ListWebhooksForSponsor(ctx, "W3A-MBR-001")
	if len(whs) != 1 {
		t.Errorf("list webhooks = %d, want 1", len(whs))
	}

	// Not-found shape.
	_, err = s.GetApplication(ctx, "app-999")
	if !errors.Is(err, types.ErrNotFound) {
		t.Errorf("missing app expected ErrNotFound, got %v", err)
	}
}

func TestMemoryStore(t *testing.T) {
	runStoreSuite(t, store.NewMemoryStore())
}

func TestBaseStore(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "onboarding.db")
	s, err := store.NewBaseStore(context.Background(), path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	runStoreSuite(t, s)
}
