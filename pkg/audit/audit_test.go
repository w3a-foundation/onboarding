package audit_test

import (
	"context"
	"testing"

	"github.com/w3a/onboarding/pkg/audit"
	"github.com/w3a/onboarding/pkg/store"
	"github.com/w3a/onboarding/pkg/types"
)

func TestWriteAndList(t *testing.T) {
	w := audit.New(store.NewMemoryStore())

	id1, err := w.Write(context.Background(), &types.AuditEntry{
		ApplicationID: "app-1",
		Actor:         "applicant:app-1",
		ActorRole:     audit.RoleApplicant,
		Action:        audit.ActionSubmit,
		NextState:     types.StateSubmitted,
		Rationale:     "intake",
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if id1 == "" {
		t.Error("write returned empty id")
	}

	entries, err := w.List(context.Background(), "app-1")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("list = %d, want 1", len(entries))
	}
	if entries[0].ID != id1 {
		t.Errorf("id mismatch: %s vs %s", entries[0].ID, id1)
	}
	if entries[0].CreatedAt.IsZero() {
		t.Error("CreatedAt not stamped")
	}
}

func TestWriteRejectsIncomplete(t *testing.T) {
	w := audit.New(store.NewMemoryStore())
	if _, err := w.Write(context.Background(), &types.AuditEntry{}); err == nil {
		t.Error("expected error for empty entry")
	}
	if _, err := w.Write(context.Background(), &types.AuditEntry{ApplicationID: "x"}); err == nil {
		t.Error("expected error for missing actor")
	}
	if _, err := w.Write(context.Background(), &types.AuditEntry{ApplicationID: "x", Actor: "a"}); err == nil {
		t.Error("expected error for missing action")
	}
}

func TestGenIDUnique(t *testing.T) {
	seen := make(map[string]struct{})
	for i := 0; i < 1000; i++ {
		id := audit.GenID()
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate id %q after %d iterations", id, i)
		}
		seen[id] = struct{}{}
	}
}
