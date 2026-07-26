# Incident response runbook — `onboardingd`

This runbook is for the on-call engineer at 03:00. Read top-to-bottom
once before your first on-call shift. Reference it during pages.

## Severity classification

| Sev | Definition | Examples | Page |
|---|---|---|---|
| **Sev1** | Service unavailable, OR member application data exposure suspected, OR key-material compromise suspected. | `/health` returns non-2xx; pod crashloop; KMS unreachable from pod; KEK leaked; CEK leaked; reviewer JWT verification failing globally. | Immediately, 24/7. Page L0 + L1 + L2 (if data exposure). |
| **Sev2** | Partial degradation — one endpoint, one tier of users, OR one upstream dependency. | `POST /applications` fails but `GET /applications` works; JWKS cache stale > 1 h; webhook delivery success rate < 95 %; latency p99 > 5 s on `POST /applications`. | Immediately during business hours; within 1 h overnight. Page L0. |
| **Sev3** | Single feature, single sponsor, single application. | One sponsor's webhook URL returns 500; one application stuck in `UNDER_REVIEW` past SLA. | Business hours. Slack `#w3a-oncall`. |
| **Sev4** | Cosmetic, non-functional, or informational. | Log warning about deprecated env var; metric gap on dashboard; documentation drift. | Backlog. |

## First 15 minutes (every page)

1. **Acknowledge in PagerDuty within 5 minutes.** The on-call schedule
   `w3a-onboarding-primary` auto-escalates to L3 at 15 minutes unack.
2. **Post a status in `#w3a-incidents`** (Slack). Template:
   ```
   :rotating_light: Sev<N> opened. <one-line symptom>. On-call: @<you>. Investigating.
   ```
3. **Page additional responders if Sev1 or Sev2.**
   - Sev1, any: page L1 (platform on-call) — PagerDuty service
     `lux-platform-primary`.
   - Sev1 with member data / key exposure: page L2 (General Counsel) —
     Slack DM + phone (number in PagerDuty contact roster).
   - Sev2 cluster-wide: page L1.
4. **Open the incident document.** Create a new entry under
   `~/work/w3a/onboarding/runbooks/incidents/<YYYY-MM-DD>-<short-slug>.md`
   from the template at the bottom of this file. The document is the
   running log; update it as facts emerge.
5. **Update `status.w3a.foundation`** if member-facing
   (component: `onboarding`, status: `degraded` or `major outage`).

## Diagnostic tree

Work top-to-bottom; stop at the first node that explains the symptom.

```
[1] curl https://onboarding.w3a.foundation/v1/onboarding/health
       ├── 200 → service is up. Move to [2].
       └── timeout/5xx/connection refused
                ├── kubectl -n w3a-prod get pods -l app=onboardingd
                │      └── pods Pending → cluster pressure → L1
                │      └── pods CrashLoopBackOff → kubectl logs → [3]
                │      └── pods Running but not Ready → /ready failing → [3]
                └── Ingress / DNS issue → curl direct to pod IP → L1

[2] curl https://onboarding.w3a.foundation/v1/onboarding/ready
       ├── 200 with jwks_age_s < 3600 → service is healthy, symptom is elsewhere → [4]
       ├── 500 store error → SQLite issue → [5]
       └── jwks_age_s > 3600 → JWKS refresh failing → [6]

[3] kubectl -n w3a-prod logs -l app=onboardingd --tail=200
       ├── "store: open: ..." → SQLite file unreadable → [5]
       ├── "kms: KEK missing" or "kms: unwrap failed" → KMS issue → [7]
       ├── "jwks fetch: ..." → JWKS endpoint unreachable → [6]
       ├── "ONBOARDING_HMAC_SECRET: ..." → secret missing → check KMSSecret CRD
       └── panic / fatal → grab stack trace, attach to incident doc, page L0

[4] Specific endpoint failing? Grep audit log for the application id.
       kubectl -n w3a-prod exec deploy/onboardingd -- sqlite3 /data/onboarding.db \
         "SELECT * FROM audit_log WHERE application_id='<id>' ORDER BY created_at DESC LIMIT 20;"

[5] SQLite issue.
       kubectl -n w3a-prod exec deploy/onboardingd -- ls -la /data/
       kubectl -n w3a-prod exec deploy/onboardingd -- sqlite3 /data/onboarding.db "PRAGMA integrity_check;"
       ├── "ok" → not a corruption issue, look at WAL size
       └── error rows → corruption → restore from Litestream → see backup.md

[6] JWKS endpoint.
       kubectl -n w3a-prod run --rm -it jwks-check --image=curlimages/curl \
         -- curl -sf https://iam.w3a.foundation/.well-known/jwks.json | jq .
       ├── 200 → cache refresh not running → bounce pods → kubectl rollout restart
       └── timeout / 5xx → IAM down → page IAM owner, set status:degraded

[7] KMS.
       kubectl -n w3a-prod exec deploy/onboardingd -- env | grep ONBOARDING_KMS_
       kubectl -n w3a-prod run --rm -it kms-check --image=curlimages/curl \
         -- curl -sf "${ONBOARDING_KMS_ENDPOINT}/health"
       ├── 200 → service account credentials may be wrong → rotate per key-rotation.md
       └── timeout / 5xx → KMS down → page L1 immediately, Sev1

[8] DB lock check (high write contention).
       kubectl -n w3a-prod exec deploy/onboardingd -- sqlite3 /data/onboarding.db \
         ".timeout 1000" "SELECT 1;"
       ├── "database is locked" → another writer (only one allowed in BaseStore) → kubectl rollout restart
       └── ok → not a lock issue

[9] ZIP listener.
       kubectl -n w3a-prod exec deploy/onboardingd -- wget -qO- http://localhost:8080/v1/onboarding/health
       ├── ok → listener up, ingress is the issue → L1
       └── refused → listener not bound → check ONBOARDING_LISTEN env, kubectl rollout restart
```

## Recovery actions

In rough order of escalation.

### R1. Restart a single pod

```sh
kubectl -n w3a-prod delete pod <pod-name>
# The Deployment recreates with the same image and config.
```
Safe at any time — `maxUnavailable: 0` keeps the service up.

### R2. Restart the whole deployment

```sh
kubectl -n w3a-prod rollout restart deployment/onboardingd
kubectl -n w3a-prod rollout status deployment/onboardingd --timeout=5m
```
Use for: JWKS cache stuck stale, env var refresh needed, slow memory
leak. Drops in-flight applicant connections (no graceful drain for
applicant tokens — they reconnect).

### R3. Roll back to the previous image

```sh
kubectl -n w3a-prod rollout undo deployment/onboardingd
kubectl -n w3a-prod rollout status deployment/onboardingd --timeout=5m
```
Use when: the symptom started immediately after a deploy. See
[`deploy.md`](deploy.md) for caveats around schema rollback.

### R4. Fail over to standby

We do not run a hot standby pair — replicas are stateful through the
shared SQLite file (per-pod local SQLite, no replication; multiple
replicas only safe for read traffic, single writer for `POST`s).
HPA scaling is bounded at `replicas: 2..10` for read load. If a single
node is unhealthy, drain it:

```sh
kubectl drain <node-name> --ignore-daemonsets --delete-emptydir-data
# K8s reschedules pods. Confirm they come up Ready.
```

### R5. Restore from Litestream backup

For SQLite corruption or accidental data loss. See
[`backup.md`](backup.md) for the full restore procedure. RTO target
< 4 h; RPO target < 5 min.

```sh
# In the pod, stop the listener (cordon ingress first).
litestream restore -o /data/onboarding.db.restored -timestamp <ISO8601> s3://w3a-onboarding-litestream/onboarding.db
mv /data/onboarding.db /data/onboarding.db.broken
mv /data/onboarding.db.restored /data/onboarding.db
kubectl -n w3a-prod rollout restart deployment/onboardingd
```

### R6. Emergency key revoke / rotate

See [`key-rotation.md`](key-rotation.md) Procedure E.

## Post-incident process

| Window | Owner | Deliverable |
|---|---|---|
| Within 1 h of resolution | L0 | Close PagerDuty incident; clear status page; final status message in `#w3a-incidents`. |
| Within 24 h | L0 | Incident report draft delivered to General Counsel (L2). Include timeline, impact, root cause hypothesis, what worked, what did not. |
| Within 72 h | L0 + relevant SMEs | Post-mortem filed in repo under `~/work/w3a/onboarding/runbooks/incidents/<date>-<slug>.md`. Includes RCA, remediation actions (with owners + dates), preventive actions, and updates to this runbook if any. |

### Incident document template

```markdown
# Incident <YYYY-MM-DD> — <short slug>

**Severity:** Sev<N>
**Opened (UTC):** <ISO8601>
**Resolved (UTC):** <ISO8601>
**Duration:** <hh:mm>
**On-call:** <name>
**Responders:** <names>

## Summary

<one paragraph for the General Counsel reading at 09:00>

## Impact

- Member applications affected: <count or "none">
- Audit-log gaps: <yes/no, with timeframe>
- Data exposure: <yes/no, with notification owner>
- SLO breach: <yes/no, against which SLO>

## Timeline (UTC)

- HH:MM — symptom first observed
- HH:MM — page acknowledged
- HH:MM — root cause identified
- HH:MM — mitigation applied
- HH:MM — fully resolved

## Root cause

<technical explanation, in present tense>

## What worked

- <bullet>

## What did not

- <bullet>

## Remediation actions

| Action | Owner | Due |
|---|---|---|
| <…> | <…> | <date> |

## Preventive actions

| Action | Owner | Due |
|---|---|---|
| <…> | <…> | <date> |

## Runbook updates

- <file:section that needs updating, with link to PR>
```

## Cross-references

- Charter §8 (Governance and Coordination):
  [`~/work/w3a/legal/charters/CHARTER.md`](../../legal/charters/CHARTER.md)
- Architecture: [`../README.md`](../README.md)
- Backup / restore: [`backup.md`](backup.md)
- Key rotation: [`key-rotation.md`](key-rotation.md)

## Pager escalation

| From | To | Trigger |
|---|---|---|
| L0 | L3 (backup owner) | 15 min unack on Sev1 / Sev2. |
| L0 | L1 (platform) | Cluster-scope, KMS down, IAM down, Litestream destination down. |
| L0 | L2 (General Counsel) | Sev1 with member-data exposure, key compromise, or audit-log gap. |
| L0 | Status page | Any member-facing Sev1 / Sev2 within 5 minutes of triage. |
