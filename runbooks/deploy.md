# Deploy runbook — `onboardingd`

Roll a new `ghcr.io/w3a/onboarding:<tag>` image into one of the three
target environments with zero downtime, sealed under KMS, and verified
end-to-end before the deploy is marked green.

## Target environments

| Env | Cluster | Namespace | Hostname | Replicas | Audience |
|---|---|---|---|---|---|
| dev | DOKS `lux-dev-k8s` (sfo3) | `w3a-dev` | `onboarding.dev.w3a.foundation` | 1 | Engineering only. |
| staging | DOKS `lux-test-k8s` (sfo3) | `w3a-staging` | `onboarding.staging.w3a.foundation` | 2 | Reviewer dry-runs. |
| prod | DOKS `lux-k8s` (sfo3) | `w3a-prod` | `onboarding.w3a.foundation` | 3 | Live members. |

**Cluster choice.** Per `~/work/lux/CLAUDE.md`, lux-family services run
on DOKS (sfo3 region, shared VPC with Lux). `onboarding` is in that
family. Fly.io is permitted only as an alternate substrate for an
early-stage dev preview; never for staging or prod. Per `~/.claude/CLAUDE.md`,
we do not use GKE or generic K8s for lux-family services — DOKS is
canonical.

**Image registry.** `ghcr.io/w3a/onboarding:<tag>`. Tags are immutable.
Images are built in CI (Tekton on `platform.hanzo.ai`) for `linux/amd64`
and `linux/arm64` in parallel on native runners — **never on a
developer laptop, never via QEMU** (per `~/.claude/CLAUDE.md`).

## Helm chart structure

> TODO (operator team) — write the chart skeleton under
> `~/work/w3a/onboarding/deploy/helm/onboarding/` with the layout below
> and pin it to the GitOps repo `w3a-foundation/infra`. Until then,
> deploys go through the kustomize overlay at `~/work/hanzo/platform`.

```
deploy/helm/onboarding/
├── Chart.yaml                # chart name "onboarding", version follows app SemVer (patch-bump only)
├── values.yaml               # defaults: image tag, replicas, resources, KMSSecret refs
├── values-dev.yaml           # dev overrides
├── values-staging.yaml       # staging overrides
├── values-prod.yaml          # prod overrides
└── templates/
    ├── deployment.yaml       # rolling strategy: maxSurge 1, maxUnavailable 0
    ├── service.yaml          # ClusterIP :8080
    ├── ingress.yaml          # hanzoai/ingress route (NEVER nginx, NEVER caddy)
    ├── hpa.yaml              # CPU target 70%, replicas 2..10 (prod)
    ├── pdb.yaml              # minAvailable 1 (dev) / 2 (staging+prod)
    ├── kmssecret.yaml        # KMSSecret CRDs (one per secret env var)
    ├── servicemonitor.yaml   # Prometheus scrape (after /metrics lands)
    └── networkpolicy.yaml    # egress: KMS, IAM JWKS, S3, webhook destinations
```

## Pre-deploy checklist

| | Check | Where |
|---|---|---|
| 1 | CI build green for the target tag | GitHub Actions on `w3a-foundation/onboarding` (or Tekton on `platform.hanzo.ai`). |
| 2 | `go test ./... -race` green | CI. |
| 3 | `go vet ./...` clean | CI. |
| 4 | Image present in GHCR for both architectures | `gh api /orgs/w3a/packages/container/onboarding/versions \| jq '.[0]'` |
| 5 | KMSSecret CRDs present for every required env var (see table below) | `kubectl -n <ns> get kmssecret` |
| 6 | Hanzo IAM application `w3a-onboarding` registered with audience claim matching `ONBOARDING_IAM_AUDIENCE` | `iam.w3a.foundation` admin → Apps |
| 7 | JWKS endpoint reachable from cluster | `kubectl -n <ns> run --rm -it jwks-check --image=curlimages/curl -- curl -sf https://iam.w3a.foundation/.well-known/jwks.json` |

### Required env vars (all from KMSSecret)

| Env var | KMS path | Purpose |
|---|---|---|
| `ONBOARDING_HMAC_SECRET` | `w3a/onboarding/hmac_applicant_b64` | Signs applicant-tier tokens. |
| `ONBOARDING_SUBMIT_HMAC` | `w3a/onboarding/hmac_submit_b64` | Public submit anti-spam HMAC. |
| `ONBOARDING_KMS_CLIENT_ID` | `w3a/onboarding/kms_client_id` | KMS svc-account id. |
| `ONBOARDING_KMS_SECRET` | `w3a/onboarding/kms_client_secret` | KMS svc-account secret. |

Non-secret env vars (`ONBOARDING_LISTEN`, `ONBOARDING_DB_PATH`,
`ONBOARDING_IAM_ISSUER`, `ONBOARDING_IAM_AUDIENCE`, `ONBOARDING_KMS_ENDPOINT`,
`ONBOARDING_KMS_IAM_URL`, `ONBOARDING_KMS_ORG`, `ONBOARDING_KEK_VERSION`)
ship in the Deployment manifest directly.

## Rolling deploy

Strategy is `RollingUpdate` with `maxSurge: 1` and `maxUnavailable: 0`
— the cluster never drops below the configured replica count. Readiness
gate uses `/v1/onboarding/ready` which validates store reachability and
JWKS freshness.

```sh
# Set target.
ENV=prod
NS=w3a-${ENV}
TAG=v0.4.7                                # patch-bump only — never minor / major without explicit GC approval

# Helm path (after the chart lands).
helm upgrade --install onboarding \
  ./deploy/helm/onboarding \
  --namespace ${NS} \
  --values ./deploy/helm/onboarding/values-${ENV}.yaml \
  --set image.tag=${TAG} \
  --wait --timeout 5m

# kustomize path (interim).
kubectl -n ${NS} set image deployment/onboardingd onboardingd=ghcr.io/w3a/onboarding:${TAG}
kubectl -n ${NS} rollout status deployment/onboardingd --timeout=5m
```

The init container runs migrations against the mounted SQLite volume
before the main container starts. If the migration init container
exits non-zero, the rollout pauses; investigate before proceeding.

## Zero-downtime DB migrations (Hanzo Base)

Migrations are embedded in the binary (`pkg/store/migrations/*.sql`,
loaded via `embed.FS`). Every migration applies on pod start before the
HTTP listener opens. To stay zero-downtime:

1. **Forward-compatible only.** A migration must leave the previous
   binary version still able to read the schema (expand-contract: add
   nullable column → backfill → flip NOT NULL in a later release).
2. **One file per change, lexicographic order.** `0002_add_column.sql`,
   not `add_column_2026_05.sql`.
3. **Idempotent at the SQL level.** `CREATE TABLE IF NOT EXISTS`,
   `ALTER TABLE … ADD COLUMN` guarded by a `pragma_table_info` check.
4. **Test in staging first.** Roll the new image to `w3a-staging`,
   confirm `/v1/onboarding/ready` returns 200 and a smoke test passes,
   then proceed to prod.

See [`schema-migration.md`](schema-migration.md) for the full pattern.

## First-deploy ceremony (prod only, once)

The very first prod deploy needs a sealing ceremony — without it,
`onboardingd` will fail to start because the KEK does not exist in KMS.

1. **Seed the KMS root key.** Generate the W3A onboarding KEK as 32
   random bytes and store under `w3a/onboarding/kek`:
   ```sh
   head -c 32 /dev/urandom | base64 | kms put w3a/onboarding/kek
   kms get w3a/onboarding/kek | base64 -d | wc -c        # → 32
   ```
   Capture the resulting `key_version` (should be `1`).
2. **Provision the IAM tenant + app.** In Hanzo IAM
   (`iam.w3a.foundation`) create:
   - Tenant `w3a` (already exists for the foundation; reuse).
   - App `w3a-onboarding` with audience claim `w3a-onboarding`,
     callback URLs `https://onboarding.w3a.foundation/oauth/callback`
     (reviewer console UI), and a service-account child app
     `w3a-onboarding-kms-client` whose credentials are what
     `ONBOARDING_KMS_CLIENT_ID` / `ONBOARDING_KMS_SECRET` point at.
3. **Verify the JWKS endpoint.** From inside the cluster:
   ```sh
   kubectl -n w3a-prod run --rm -it jwks-check --image=curlimages/curl \
     -- curl -sf https://iam.w3a.foundation/.well-known/jwks.json | jq .
   ```
   Expect one or more RSA public keys with `use: sig`, `alg: RS256`.
4. **Seed the HMAC secrets.** Two independent 32-byte secrets, one for
   applicant-tier token signing, one for the public submit HMAC:
   ```sh
   head -c 32 /dev/urandom | base64 | kms put w3a/onboarding/hmac_applicant_b64
   head -c 32 /dev/urandom | base64 | kms put w3a/onboarding/hmac_submit_b64
   ```
   The KMSSecret CRDs sync these into the pod env. Subsequent rotations
   follow [`key-rotation.md`](key-rotation.md).
5. **Apply the manifests.** First Helm install or kustomize apply.
   Confirm the init container migration step ran exactly once.
6. **Smoke-test from outside the cluster** (see Post-deploy verification
   below) and **only then** flip Cloudflare to proxy the prod hostname.

## Rollback

```sh
# Roll back to the immediately previous image.
kubectl -n w3a-prod rollout undo deployment/onboardingd

# Or roll back to a specific tag.
kubectl -n w3a-prod set image deployment/onboardingd onboardingd=ghcr.io/w3a/onboarding:v0.4.6
kubectl -n w3a-prod rollout status deployment/onboardingd --timeout=5m
```

**Schema rollback.** Forward-only by policy. If the new migration is
incompatible with the prior binary, rolling back the image alone is
unsafe — you must either (a) ship a remediating forward migration that
restores compatibility, or (b) restore the SQLite database from the
Litestream backup taken immediately before the deploy. See
[`backup.md`](backup.md) for the restore procedure.

## Post-deploy verification

```sh
HOST=onboarding.w3a.foundation

# 1. Liveness.
curl -sf https://${HOST}/v1/onboarding/health | jq .
# → {"status": "ok"}

# 2. Readiness.
curl -sf https://${HOST}/v1/onboarding/ready | jq .
# → {"status": "ready", "jwks_age_s": <small integer>}

# 3. Smoke test of POST /applications (rejects without HMAC — that's the test).
curl -s -o /dev/null -w "%{http_code}\n" -X POST https://${HOST}/v1/onboarding/applications \
  -H 'Content-Type: application/json' \
  -d '{"entity_name":"smoke","jurisdiction":"US","contribution_category":"Infrastructure","contact_email":"smoke@example.test","material":"AA==","signature":"0000"}'
# → 401  (invalid submit signature — confirms the listener, HMAC validation, JSON binding, and KMS unwrap reachability all work)

# 4. JWKS freshness (must be < 1h).
curl -s https://${HOST}/v1/onboarding/ready | jq '.jwks_age_s'

# 5. Pod-level checks.
kubectl -n w3a-prod get pods -l app=onboardingd
kubectl -n w3a-prod logs -l app=onboardingd --tail=50
```

## Post-deploy notification

- Post in `#w3a-onboarding-deploys` with: env, tag, rollout duration,
  verification command output.
- Page on failure: PagerDuty service `w3a-onboarding-primary`
  (Sev2 if deploy fails before traffic shifts; Sev1 if traffic shifts
  and verification fails).

> TODO (operator team): wire PagerDuty + Slack integrations into the
> CI deploy pipeline so this notification fires automatically.

## Pager escalation

L0 owns the deploy. If post-deploy verification fails:

- Roll back immediately (above).
- Page L0 (PagerDuty `w3a-onboarding-primary`) with severity Sev2.
- If rollback also fails, escalate to L3 within 15 min and to L1
  (platform / KMS / DOKS) if the failure is cluster-scope.
- If member application data may have been exposed during the failure
  window, page L2 (General Counsel) per [`incident-response.md`](incident-response.md).
