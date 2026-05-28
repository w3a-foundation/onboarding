// Package store is the W3A onboarding persistence layer. The Store
// interface decouples handlers from the backing engine; BaseStore is
// the production binding (SQLite via modernc, WAL on, the canonical
// Hanzo Base pragma list); MemoryStore is the in-process binding for
// unit tests.
//
// Schema lives in pkg/store/migrations/ and is embedded into the
// binary. WAL mode + Litestream replication are configured at the DSN
// level — operators point LITESTREAM_REPLICA at S3 / R2 / GCS / MinIO
// and the WAL streams continuously; the store itself does no
// replication work.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/w3a/onboarding/pkg/store/migrations"
	"github.com/w3a/onboarding/pkg/types"

	_ "modernc.org/sqlite"
)

// Store is the persistence surface. Every method takes context.Context
// for cancellation; every method returns types.ErrNotFound on missing
// keys so callers can errors.Is them uniformly.
type Store interface {
	// Application lifecycle.
	CreateApplication(ctx context.Context, a *types.Application) error
	GetApplication(ctx context.Context, id string) (*types.Application, error)
	UpdateApplicationState(ctx context.Context, id string, next types.State) error
	ListApplications(ctx context.Context, filter ApplicationFilter) ([]*types.Application, error)

	// Reviewer registry.
	UpsertReviewer(ctx context.Context, r *types.Reviewer) error
	GetReviewer(ctx context.Context, id string) (*types.Reviewer, error)

	// Reviews + votes.
	CreateReview(ctx context.Context, r *types.Review) error
	ListReviews(ctx context.Context, applicationID string) ([]*types.Review, error)
	CreateVote(ctx context.Context, v *types.Vote) error
	ListVotes(ctx context.Context, applicationID string) ([]*types.Vote, error)

	// Audit log.
	AppendAudit(ctx context.Context, e *types.AuditEntry) error
	ListAudit(ctx context.Context, applicationID string) ([]*types.AuditEntry, error)

	// Webhook subscriptions.
	CreateWebhook(ctx context.Context, w *types.WebhookSubscription) error
	ListWebhooksForSponsor(ctx context.Context, sponsor string) ([]*types.WebhookSubscription, error)

	// Lifecycle.
	Close() error
}

// ApplicationFilter is the criteria set for ListApplications.
type ApplicationFilter struct {
	State                types.State
	Jurisdiction         string
	ContributionCategory types.ContributionCategory
	Limit                int // 0 → default 100
	Offset               int
}

// BaseStore is the production-grade SQLite-backed Store. It uses the
// canonical Hanzo Base pragma list (busy_timeout, WAL, NORMAL sync,
// foreign keys on, MEMORY temp store, 32 MiB cache).
type BaseStore struct {
	db *sql.DB
}

// canonicalPragmas is the same pragma string Hanzo Base ships in
// core/db_connect.go. Keeping it byte-for-byte identical means a
// future operator who runs Hanzo Base alongside this service sees the
// same engine tuning.
const canonicalPragmas = "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=journal_size_limit(200000000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-32000)"

// NewBaseStore opens a SQLite file at dbPath, applies the canonical
// pragmas, and runs every embedded migration. Returns the open store
// or an error if any step fails.
func NewBaseStore(ctx context.Context, dbPath string) (*BaseStore, error) {
	if dbPath == "" {
		return nil, errors.New("store: dbPath is required")
	}
	db, err := sql.Open("sqlite", dbPath+canonicalPragmas)
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	// modernc.org/sqlite is single-writer; one connection avoids the
	// "database is locked" path under burst writes.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: ping: %w", err)
	}
	s := &BaseStore{db: db}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// migrate applies every embedded *.sql migration in lexicographic
// order, exactly once per filename. The schema_migrations table
// tracks applied migrations.
func (s *BaseStore) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
        name TEXT PRIMARY KEY NOT NULL,
        applied_at TEXT NOT NULL
    )`); err != nil {
		return fmt.Errorf("store: ensure migrations table: %w", err)
	}

	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return fmt.Errorf("store: read migrations: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)

	for _, name := range names {
		var applied bool
		row := s.db.QueryRowContext(ctx, `SELECT 1 FROM schema_migrations WHERE name = ?`, name)
		var dummy int
		switch err := row.Scan(&dummy); {
		case err == nil:
			applied = true
		case errors.Is(err, sql.ErrNoRows):
			// not yet applied
		default:
			return fmt.Errorf("store: check migration %s: %w", name, err)
		}
		if applied {
			continue
		}
		body, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			return fmt.Errorf("store: read migration %s: %w", name, err)
		}
		if _, err := s.db.ExecContext(ctx, string(body)); err != nil {
			return fmt.Errorf("store: apply migration %s: %w", name, err)
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO schema_migrations(name, applied_at) VALUES (?, ?)`,
			name, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("store: record migration %s: %w", name, err)
		}
	}
	return nil
}

// Close releases the underlying *sql.DB.
func (s *BaseStore) Close() error { return s.db.Close() }

// ---- applications --------------------------------------------------

func (s *BaseStore) CreateApplication(ctx context.Context, a *types.Application) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO applications(
        id, entity_name, jurisdiction, contribution_category, contact_email,
        sponsor_member_ref, summary, state,
        material_ciphertext, material_wrapped_cek, material_aad, material_key_version,
        created_at, updated_at)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.EntityName, a.Jurisdiction, string(a.ContributionCategory), a.ContactEmail,
		a.SponsorMemberRef, a.Summary, string(a.State),
		a.MaterialCiphertext, a.MaterialWrappedCEK, a.MaterialAAD, a.MaterialKeyVersion,
		formatTime(a.CreatedAt), formatTime(a.UpdatedAt))
	if err != nil {
		if isUniqueErr(err) {
			return types.ErrAlreadyExists
		}
		return fmt.Errorf("store: create application: %w", err)
	}
	return nil
}

func (s *BaseStore) GetApplication(ctx context.Context, id string) (*types.Application, error) {
	row := s.db.QueryRowContext(ctx, `SELECT
        id, entity_name, jurisdiction, contribution_category, contact_email,
        sponsor_member_ref, summary, state,
        material_ciphertext, material_wrapped_cek, material_aad, material_key_version,
        created_at, updated_at
        FROM applications WHERE id = ?`, id)
	return scanApplication(row)
}

func (s *BaseStore) UpdateApplicationState(ctx context.Context, id string, next types.State) error {
	res, err := s.db.ExecContext(ctx, `UPDATE applications SET state = ?, updated_at = ? WHERE id = ?`,
		string(next), formatTime(time.Now().UTC()), id)
	if err != nil {
		return fmt.Errorf("store: update state: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return types.ErrNotFound
	}
	return nil
}

func (s *BaseStore) ListApplications(ctx context.Context, f ApplicationFilter) ([]*types.Application, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	q := `SELECT id, entity_name, jurisdiction, contribution_category, contact_email,
        sponsor_member_ref, summary, state,
        material_ciphertext, material_wrapped_cek, material_aad, material_key_version,
        created_at, updated_at
        FROM applications WHERE 1=1`
	args := make([]any, 0, 5)
	if f.State != "" {
		q += " AND state = ?"
		args = append(args, string(f.State))
	}
	if f.Jurisdiction != "" {
		q += " AND jurisdiction = ?"
		args = append(args, f.Jurisdiction)
	}
	if f.ContributionCategory != "" {
		q += " AND contribution_category = ?"
		args = append(args, string(f.ContributionCategory))
	}
	q += " ORDER BY created_at DESC LIMIT ? OFFSET ?"
	args = append(args, limit, f.Offset)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list applications: %w", err)
	}
	defer rows.Close()
	out := make([]*types.Application, 0)
	for rows.Next() {
		a, err := scanApplication(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// rowScanner abstracts sql.Row and sql.Rows for shared scanApplication.
type rowScanner interface {
	Scan(dest ...any) error
}

func scanApplication(r rowScanner) (*types.Application, error) {
	var (
		a              types.Application
		category, st   string
		createdAt, ua  string
		material, wcek []byte
		aad            []byte
		ver            int
	)
	if err := r.Scan(&a.ID, &a.EntityName, &a.Jurisdiction, &category, &a.ContactEmail,
		&a.SponsorMemberRef, &a.Summary, &st,
		&material, &wcek, &aad, &ver,
		&createdAt, &ua); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, types.ErrNotFound
		}
		return nil, fmt.Errorf("store: scan application: %w", err)
	}
	a.ContributionCategory = types.ContributionCategory(category)
	a.State = types.State(st)
	a.MaterialCiphertext = material
	a.MaterialWrappedCEK = wcek
	a.MaterialAAD = aad
	a.MaterialKeyVersion = ver
	a.CreatedAt = parseTime(createdAt)
	a.UpdatedAt = parseTime(ua)
	return &a, nil
}

// ---- reviewers ----------------------------------------------------

func (s *BaseStore) UpsertReviewer(ctx context.Context, r *types.Reviewer) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO reviewers(id, display_name, email, is_committee, gc_override, created_at)
        VALUES (?, ?, ?, ?, ?, ?)
        ON CONFLICT(id) DO UPDATE SET display_name = excluded.display_name,
            email = excluded.email,
            is_committee = excluded.is_committee,
            gc_override = excluded.gc_override`,
		r.ID, r.DisplayName, r.Email,
		boolToInt(r.IsCommittee), boolToInt(r.GCOverride),
		formatTime(r.CreatedAt))
	if err != nil {
		return fmt.Errorf("store: upsert reviewer: %w", err)
	}
	return nil
}

func (s *BaseStore) GetReviewer(ctx context.Context, id string) (*types.Reviewer, error) {
	row := s.db.QueryRowContext(ctx, `SELECT id, display_name, email, is_committee, gc_override, created_at
        FROM reviewers WHERE id = ?`, id)
	var (
		r          types.Reviewer
		committee  int
		override   int
		createdAt  string
	)
	if err := row.Scan(&r.ID, &r.DisplayName, &r.Email, &committee, &override, &createdAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, types.ErrNotFound
		}
		return nil, fmt.Errorf("store: get reviewer: %w", err)
	}
	r.IsCommittee = committee != 0
	r.GCOverride = override != 0
	r.CreatedAt = parseTime(createdAt)
	return &r, nil
}

// ---- reviews -------------------------------------------------------

func (s *BaseStore) CreateReview(ctx context.Context, r *types.Review) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO reviews(id, application_id, reviewer_id, recommendation, rationale, created_at)
        VALUES (?, ?, ?, ?, ?, ?)`,
		r.ID, r.ApplicationID, r.ReviewerID, r.Recommendation, r.Rationale, formatTime(r.CreatedAt))
	if err != nil {
		if isUniqueErr(err) {
			return types.ErrAlreadyExists
		}
		return fmt.Errorf("store: create review: %w", err)
	}
	return nil
}

func (s *BaseStore) ListReviews(ctx context.Context, applicationID string) ([]*types.Review, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, application_id, reviewer_id, recommendation, rationale, created_at
        FROM reviews WHERE application_id = ? ORDER BY created_at ASC`, applicationID)
	if err != nil {
		return nil, fmt.Errorf("store: list reviews: %w", err)
	}
	defer rows.Close()
	out := make([]*types.Review, 0)
	for rows.Next() {
		var (
			r         types.Review
			createdAt string
		)
		if err := rows.Scan(&r.ID, &r.ApplicationID, &r.ReviewerID, &r.Recommendation, &r.Rationale, &createdAt); err != nil {
			return nil, fmt.Errorf("store: scan review: %w", err)
		}
		r.CreatedAt = parseTime(createdAt)
		out = append(out, &r)
	}
	return out, rows.Err()
}

// ---- votes --------------------------------------------------------

func (s *BaseStore) CreateVote(ctx context.Context, v *types.Vote) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO votes(id, application_id, reviewer_id, choice, rationale, created_at)
        VALUES (?, ?, ?, ?, ?, ?)`,
		v.ID, v.ApplicationID, v.ReviewerID, string(v.Choice), v.Rationale, formatTime(v.CreatedAt))
	if err != nil {
		if isUniqueErr(err) {
			return types.ErrAlreadyExists
		}
		return fmt.Errorf("store: create vote: %w", err)
	}
	return nil
}

func (s *BaseStore) ListVotes(ctx context.Context, applicationID string) ([]*types.Vote, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, application_id, reviewer_id, choice, rationale, created_at
        FROM votes WHERE application_id = ? ORDER BY created_at ASC`, applicationID)
	if err != nil {
		return nil, fmt.Errorf("store: list votes: %w", err)
	}
	defer rows.Close()
	out := make([]*types.Vote, 0)
	for rows.Next() {
		var (
			v         types.Vote
			choice    string
			createdAt string
		)
		if err := rows.Scan(&v.ID, &v.ApplicationID, &v.ReviewerID, &choice, &v.Rationale, &createdAt); err != nil {
			return nil, fmt.Errorf("store: scan vote: %w", err)
		}
		v.Choice = types.VoteChoice(choice)
		v.CreatedAt = parseTime(createdAt)
		out = append(out, &v)
	}
	return out, rows.Err()
}

// ---- audit --------------------------------------------------------

func (s *BaseStore) AppendAudit(ctx context.Context, e *types.AuditEntry) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO audit_log(id, application_id, actor, actor_role, action,
        prev_state, next_state, rationale, metadata, created_at)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ID, e.ApplicationID, e.Actor, e.ActorRole, e.Action,
		string(e.PrevState), string(e.NextState), e.Rationale, e.Metadata,
		formatTime(e.CreatedAt))
	if err != nil {
		return fmt.Errorf("store: append audit: %w", err)
	}
	return nil
}

func (s *BaseStore) ListAudit(ctx context.Context, applicationID string) ([]*types.AuditEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, application_id, actor, actor_role, action,
        prev_state, next_state, rationale, metadata, created_at
        FROM audit_log WHERE application_id = ? ORDER BY created_at ASC`, applicationID)
	if err != nil {
		return nil, fmt.Errorf("store: list audit: %w", err)
	}
	defer rows.Close()
	out := make([]*types.AuditEntry, 0)
	for rows.Next() {
		var (
			e           types.AuditEntry
			prev, next  string
			createdAt   string
		)
		if err := rows.Scan(&e.ID, &e.ApplicationID, &e.Actor, &e.ActorRole, &e.Action,
			&prev, &next, &e.Rationale, &e.Metadata, &createdAt); err != nil {
			return nil, fmt.Errorf("store: scan audit: %w", err)
		}
		e.PrevState = types.State(prev)
		e.NextState = types.State(next)
		e.CreatedAt = parseTime(createdAt)
		out = append(out, &e)
	}
	return out, rows.Err()
}

// ---- webhooks ----------------------------------------------------

func (s *BaseStore) CreateWebhook(ctx context.Context, w *types.WebhookSubscription) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO webhook_subscriptions(id, sponsor_member_ref, url, secret, created_at)
        VALUES (?, ?, ?, ?, ?)`, w.ID, w.SponsorMemberRef, w.URL, w.Secret, formatTime(w.CreatedAt))
	if err != nil {
		return fmt.Errorf("store: create webhook: %w", err)
	}
	return nil
}

func (s *BaseStore) ListWebhooksForSponsor(ctx context.Context, sponsor string) ([]*types.WebhookSubscription, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, sponsor_member_ref, url, secret, created_at
        FROM webhook_subscriptions WHERE sponsor_member_ref = ?`, sponsor)
	if err != nil {
		return nil, fmt.Errorf("store: list webhooks: %w", err)
	}
	defer rows.Close()
	out := make([]*types.WebhookSubscription, 0)
	for rows.Next() {
		var (
			w         types.WebhookSubscription
			createdAt string
		)
		if err := rows.Scan(&w.ID, &w.SponsorMemberRef, &w.URL, &w.Secret, &createdAt); err != nil {
			return nil, fmt.Errorf("store: scan webhook: %w", err)
		}
		w.CreatedAt = parseTime(createdAt)
		out = append(out, &w)
	}
	return out, rows.Err()
}

// ---- helpers ------------------------------------------------------

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		t = time.Now().UTC()
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		// Fall back to RFC3339 (no fractional seconds).
		t, _ = time.Parse(time.RFC3339, s)
	}
	return t
}

func isUniqueErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "PRIMARY KEY constraint failed") ||
		strings.Contains(msg, "constraint failed: UNIQUE")
}

// MemoryStore is a goroutine-safe in-process Store for unit tests. The
// implementation is deliberately naive — slice scans on every query —
// because tests work with at-most tens of rows. Never used in
// production.
type MemoryStore struct {
	mu           sync.Mutex
	applications map[string]*types.Application
	reviewers    map[string]*types.Reviewer
	reviews      []*types.Review
	votes        []*types.Vote
	audit        []*types.AuditEntry
	webhooks     []*types.WebhookSubscription
}

// NewMemoryStore returns an empty in-process Store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		applications: make(map[string]*types.Application),
		reviewers:    make(map[string]*types.Reviewer),
	}
}

// Close is a no-op for MemoryStore.
func (m *MemoryStore) Close() error { return nil }

func (m *MemoryStore) CreateApplication(_ context.Context, a *types.Application) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.applications[a.ID]; ok {
		return types.ErrAlreadyExists
	}
	clone := *a
	m.applications[a.ID] = &clone
	return nil
}

func (m *MemoryStore) GetApplication(_ context.Context, id string) (*types.Application, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.applications[id]
	if !ok {
		return nil, types.ErrNotFound
	}
	clone := *a
	return &clone, nil
}

func (m *MemoryStore) UpdateApplicationState(_ context.Context, id string, next types.State) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.applications[id]
	if !ok {
		return types.ErrNotFound
	}
	a.State = next
	a.UpdatedAt = time.Now().UTC()
	return nil
}

func (m *MemoryStore) ListApplications(_ context.Context, f ApplicationFilter) ([]*types.Application, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*types.Application, 0, len(m.applications))
	for _, a := range m.applications {
		if f.State != "" && a.State != f.State {
			continue
		}
		if f.Jurisdiction != "" && a.Jurisdiction != f.Jurisdiction {
			continue
		}
		if f.ContributionCategory != "" && a.ContributionCategory != f.ContributionCategory {
			continue
		}
		clone := *a
		out = append(out, &clone)
	}
	return out, nil
}

func (m *MemoryStore) UpsertReviewer(_ context.Context, r *types.Reviewer) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	clone := *r
	m.reviewers[r.ID] = &clone
	return nil
}

func (m *MemoryStore) GetReviewer(_ context.Context, id string) (*types.Reviewer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.reviewers[id]
	if !ok {
		return nil, types.ErrNotFound
	}
	clone := *r
	return &clone, nil
}

func (m *MemoryStore) CreateReview(_ context.Context, r *types.Review) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.reviews {
		if existing.ApplicationID == r.ApplicationID && existing.ReviewerID == r.ReviewerID {
			return types.ErrAlreadyExists
		}
	}
	clone := *r
	m.reviews = append(m.reviews, &clone)
	return nil
}

func (m *MemoryStore) ListReviews(_ context.Context, applicationID string) ([]*types.Review, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*types.Review, 0)
	for _, r := range m.reviews {
		if r.ApplicationID == applicationID {
			clone := *r
			out = append(out, &clone)
		}
	}
	return out, nil
}

func (m *MemoryStore) CreateVote(_ context.Context, v *types.Vote) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.votes {
		if existing.ApplicationID == v.ApplicationID && existing.ReviewerID == v.ReviewerID {
			return types.ErrAlreadyExists
		}
	}
	clone := *v
	m.votes = append(m.votes, &clone)
	return nil
}

func (m *MemoryStore) ListVotes(_ context.Context, applicationID string) ([]*types.Vote, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*types.Vote, 0)
	for _, v := range m.votes {
		if v.ApplicationID == applicationID {
			clone := *v
			out = append(out, &clone)
		}
	}
	return out, nil
}

func (m *MemoryStore) AppendAudit(_ context.Context, e *types.AuditEntry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	clone := *e
	m.audit = append(m.audit, &clone)
	return nil
}

func (m *MemoryStore) ListAudit(_ context.Context, applicationID string) ([]*types.AuditEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*types.AuditEntry, 0)
	for _, e := range m.audit {
		if e.ApplicationID == applicationID {
			clone := *e
			out = append(out, &clone)
		}
	}
	return out, nil
}

func (m *MemoryStore) CreateWebhook(_ context.Context, w *types.WebhookSubscription) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	clone := *w
	m.webhooks = append(m.webhooks, &clone)
	return nil
}

func (m *MemoryStore) ListWebhooksForSponsor(_ context.Context, sponsor string) ([]*types.WebhookSubscription, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*types.WebhookSubscription, 0)
	for _, w := range m.webhooks {
		if w.SponsorMemberRef == sponsor {
			clone := *w
			out = append(out, &clone)
		}
	}
	return out, nil
}
