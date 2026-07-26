# W3A Onboarding — Operator Runbooks

Production runbooks for `onboardingd`, the Web3 Alliance member-
application lifecycle service. Each runbook is the single source of
truth for one operational concern; they are written for the on-call
engineer at 03:00 and they assume read access to KMS, GitOps, the DOKS
cluster, and the audit log only.

## What this service is

`onboardingd` is a Go binary (`cmd/onboardingd`) speaking ZIP/Fiber on
`:8080`, persisting to SQLite via the Hanzo Base pragma pattern, sealing
application material under a Hanzo KMS-held KEK, and emitting outbound
state-change webhooks to sponsor members. It is the canonical onboarding
backend referenced by `Web3_Alliance.tex` §8 and the member-application
taxonomy in `members/REGISTRY.md`. See `../README.md` for architecture.

## Runbook index

| # | File | Concern | When to read |
|---|---|---|---|
| 1 | [`deploy.md`](deploy.md) | Build and roll out a new image | Every deploy. |
| 2 | [`key-rotation.md`](key-rotation.md) | KMS KEK / JWKS / HMAC rotation | Annual rotation, or on suspected compromise. |
| 3 | [`incident-response.md`](incident-response.md) | On-call triage and recovery | Any page. |
| 4 | [`monitoring.md`](monitoring.md) | Prometheus / Grafana / alerts | Dashboard / alert changes. |
| 5 | [`backup.md`](backup.md) | Litestream backups and restores | Disaster recovery; quarterly restore drill. |
| 6 | [`schema-migration.md`](schema-migration.md) | Adding / rolling out a migration | Any schema change. |
| 7 | [`capacity-planning.md`](capacity-planning.md) | Sizing and scaling | Pre-launch and quarterly review. |

## Cross-cutting references

- Architecture: [`../README.md`](../README.md)
- State machine: [`../pkg/statemachine/statemachine.go`](../pkg/statemachine/statemachine.go)
- API surface: [`../pkg/handlers/server.go`](../pkg/handlers/server.go)
- KMS envelope: [`../pkg/kms/kms.go`](../pkg/kms/kms.go)
- Charter (operational-governance context): [`~/work/w3a/legal/charters/CHARTER.md`](../../legal/charters/CHARTER.md)
- Docs site: [`~/work/w3a/docs/`](../../docs/)

## On-call rotation overview

| Tier | Role | Pages on | Notification |
|---|---|---|---|
| L0 | Service owner (Onboarding squad lead) | Sev1, Sev2 | PagerDuty primary |
| L1 | Platform on-call (infra, K8s, KMS) | Sev1 cluster-scope, KMS down | PagerDuty secondary |
| L2 | General Counsel (W3A) | Sev1 with member-data exposure, key-compromise | Slack DM + phone |
| L3 | Service owner backup | Sev1 if L0 unreachable within 15 min | PagerDuty escalation |

**Rotation:** weekly handoff Mondays 09:00 UTC, recorded in the
`#w3a-oncall` channel topic and the PagerDuty schedule
`w3a-onboarding-primary`. The on-call owns triage, mitigation, and the
post-incident report (see `incident-response.md`).

**TODOs for the operator team to wire up** (carried through every
runbook; eliminate as each is provisioned):

- PagerDuty service: `w3a-onboarding-primary` + `w3a-onboarding-secondary`
- Slack channels: `#w3a-oncall`, `#w3a-incidents`, `#w3a-onboarding-deploys`
- Status page: `status.w3a.foundation` (component `onboarding`)
- S3-compatible Litestream bucket: `w3a-onboarding-litestream` (DigitalOcean Spaces `sfo3`, primary; AWS S3 `us-east-1`, cross-region)
- Prometheus scrape job: `w3a-onboarding` (TODO: expose `/metrics` — see `monitoring.md`)
- Grafana dashboard UID: `w3a-onboarding-prod`
- KMS path: `w3a/onboarding/kek` (provisioned at `kms.w3a.foundation`)

## Pager escalation

L0 → L3 (15 min unack) → L1 (cluster-scope) → L2 (legal / data exposure).
See `incident-response.md` for the severity matrix.
