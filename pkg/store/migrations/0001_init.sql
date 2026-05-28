-- 0001_init.sql — initial onboarding schema.
--
-- Five tables: applications (the aggregate root, with sealed material),
-- reviewers (local cache of GC + Coordination Committee identities),
-- reviews (one reviewer's written assessment), votes (one committee
-- member's ballot), audit_log (immutable append-only ledger of every
-- state transition and every reviewer / committee / KMS action).
--
-- All BLOB columns hold opaque bytes — never plaintext PII.

CREATE TABLE IF NOT EXISTS applications (
    id                     TEXT PRIMARY KEY NOT NULL,
    entity_name            TEXT NOT NULL,
    jurisdiction           TEXT NOT NULL,
    contribution_category  TEXT NOT NULL,
    contact_email          TEXT NOT NULL,
    sponsor_member_ref     TEXT NOT NULL DEFAULT '',
    summary                TEXT NOT NULL DEFAULT '',
    state                  TEXT NOT NULL,
    material_ciphertext    BLOB,
    material_wrapped_cek   BLOB,
    material_aad           BLOB,
    material_key_version   INTEGER NOT NULL DEFAULT 0,
    created_at             TEXT NOT NULL,
    updated_at             TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_applications_state ON applications(state);
CREATE INDEX IF NOT EXISTS idx_applications_jurisdiction ON applications(jurisdiction);
CREATE INDEX IF NOT EXISTS idx_applications_category ON applications(contribution_category);

CREATE TABLE IF NOT EXISTS reviewers (
    id            TEXT PRIMARY KEY NOT NULL,
    display_name  TEXT NOT NULL,
    email         TEXT NOT NULL,
    is_committee  INTEGER NOT NULL DEFAULT 0,
    gc_override   INTEGER NOT NULL DEFAULT 0,
    created_at    TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS reviews (
    id              TEXT PRIMARY KEY NOT NULL,
    application_id  TEXT NOT NULL REFERENCES applications(id) ON DELETE CASCADE,
    reviewer_id     TEXT NOT NULL,
    recommendation  TEXT NOT NULL,
    rationale       TEXT NOT NULL DEFAULT '',
    created_at      TEXT NOT NULL,
    UNIQUE(application_id, reviewer_id)
);

CREATE INDEX IF NOT EXISTS idx_reviews_application ON reviews(application_id);

CREATE TABLE IF NOT EXISTS votes (
    id              TEXT PRIMARY KEY NOT NULL,
    application_id  TEXT NOT NULL REFERENCES applications(id) ON DELETE CASCADE,
    reviewer_id     TEXT NOT NULL,
    choice          TEXT NOT NULL,
    rationale       TEXT NOT NULL DEFAULT '',
    created_at      TEXT NOT NULL,
    UNIQUE(application_id, reviewer_id)
);

CREATE INDEX IF NOT EXISTS idx_votes_application ON votes(application_id);

CREATE TABLE IF NOT EXISTS audit_log (
    id              TEXT PRIMARY KEY NOT NULL,
    application_id  TEXT NOT NULL,
    actor           TEXT NOT NULL,
    actor_role      TEXT NOT NULL,
    action          TEXT NOT NULL,
    prev_state      TEXT NOT NULL DEFAULT '',
    next_state      TEXT NOT NULL DEFAULT '',
    rationale       TEXT NOT NULL DEFAULT '',
    metadata        TEXT NOT NULL DEFAULT '',
    created_at      TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_audit_application ON audit_log(application_id);
CREATE INDEX IF NOT EXISTS idx_audit_created ON audit_log(created_at);

CREATE TABLE IF NOT EXISTS webhook_subscriptions (
    id                  TEXT PRIMARY KEY NOT NULL,
    sponsor_member_ref  TEXT NOT NULL,
    url                 TEXT NOT NULL,
    secret              TEXT NOT NULL,
    created_at          TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_webhooks_sponsor ON webhook_subscriptions(sponsor_member_ref);
