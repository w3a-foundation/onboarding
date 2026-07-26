# Backup and restore runbook — Litestream

The onboarding service persists to a single SQLite file under
`/data/onboarding.db`. Litestream streams the WAL continuously to S3-
compatible object storage so we can restore to any point in time within
the retention window.

## Targets

| Target | Storage | Region | Purpose |
|---|---|---|---|
| Primary replica | DigitalOcean Spaces | `sfo3` | Co-located with the DOKS cluster. Default restore source. |
| Cross-region replica | AWS S3 | `us-east-1` | Disaster recovery — used when sfo3 is unavailable. |
| Local snapshots | EBS / volume snapshot on the PVC | sfo3 | DOKS-managed volume snapshots every 6 h, retained 7 days. Belt-and-braces. |

Bucket names:
- `s3://w3a-onboarding-litestream/onboarding.db` (DO Spaces, sfo3)
- `s3://w3a-onboarding-litestream-dr/onboarding.db` (AWS, us-east-1)

> TODO (operator team): provision both buckets. The Spaces bucket
> auto-syncs to the AWS bucket via Litestream's multi-replica config
> (below). Until both exist, restore is single-region only.

## Recovery objectives

| Metric | Target | Notes |
|---|---|---|
| RTO (Recovery Time Objective) | < 4 h | From declaring DR to service back in service. |
| RPO (Recovery Point Objective) | < 5 min | Litestream WAL stream is continuous; replica lag target is < 1 min. |

Both targets align with Charter §8 expectations for member-impacting
services.

## Litestream configuration

Ship as a sidecar (preferred — independent lifecycle from `onboardingd`)
or as a `litestream replicate` invocation in an init container followed
by detach. For W3A onboarding we run it as a sidecar so the WAL stream
survives main-container restarts.

```yaml
# deploy/helm/onboarding/templates/deployment.yaml — sidecar excerpt
- name: litestream
  image: litestream/litestream:0.3.13
  args:
    - replicate
    - -config
    - /etc/litestream.yml
  volumeMounts:
    - name: data
      mountPath: /data
    - name: litestream-config
      mountPath: /etc/litestream.yml
      subPath: litestream.yml
  env:
    - name: LITESTREAM_ACCESS_KEY_ID
      valueFrom: {secretKeyRef: {name: litestream-do, key: access_key_id}}
    - name: LITESTREAM_SECRET_ACCESS_KEY
      valueFrom: {secretKeyRef: {name: litestream-do, key: secret_access_key}}
    - name: LITESTREAM_AWS_ACCESS_KEY_ID
      valueFrom: {secretKeyRef: {name: litestream-aws, key: access_key_id}}
    - name: LITESTREAM_AWS_SECRET_ACCESS_KEY
      valueFrom: {secretKeyRef: {name: litestream-aws, key: secret_access_key}}
```

`litestream.yml` (mounted from a `ConfigMap`):

```yaml
# /etc/litestream.yml
dbs:
  - path: /data/onboarding.db
    replicas:
      - name: do-sfo3
        type: s3
        endpoint: sfo3.digitaloceanspaces.com
        bucket: w3a-onboarding-litestream
        path: onboarding.db
        region: us-east-1                     # required by SDK; ignored by DO
        access-key-id: ${LITESTREAM_ACCESS_KEY_ID}
        secret-access-key: ${LITESTREAM_SECRET_ACCESS_KEY}
        retention: 168h                       # 7 days rolling WAL
        retention-check-interval: 1h
        snapshot-interval: 24h                # one snapshot/day inside the 7d window
        validation-interval: 12h              # auto-verify integrity twice a day

      - name: aws-us-east-1
        type: s3
        bucket: w3a-onboarding-litestream-dr
        path: onboarding.db
        region: us-east-1
        access-key-id: ${LITESTREAM_AWS_ACCESS_KEY_ID}
        secret-access-key: ${LITESTREAM_AWS_SECRET_ACCESS_KEY}
        retention: 168h
        snapshot-interval: 24h
        validation-interval: 12h
```

KMSSecret CRDs sync the four access keys into the `litestream-do` and
`litestream-aws` Secrets. KMS paths:
- `w3a/onboarding/litestream_do_access_key_id`
- `w3a/onboarding/litestream_do_secret_access_key`
- `w3a/onboarding/litestream_aws_access_key_id`
- `w3a/onboarding/litestream_aws_secret_access_key`

## Retention policy

| Layer | Retention | Purpose |
|---|---|---|
| Continuous WAL (Spaces + S3) | 7 days rolling | Point-in-time recovery for routine incidents. |
| Daily snapshots (Spaces + S3) | 7 days (rolling inside retention) | One full snapshot/day within the 7-day window. |
| Monthly snapshots (Spaces + S3) | indefinitely | Long-tail compliance; copied out of Litestream into a cold prefix `s3://w3a-onboarding-litestream/monthly/<YYYYMM>/` by a monthly CronJob. |
| Volume snapshots (DOKS) | 7 days | Block-level safety net independent of Litestream. |

Monthly snapshot CronJob:

```yaml
# deploy/helm/onboarding/templates/cronjob-monthly-snapshot.yaml
apiVersion: batch/v1
kind: CronJob
metadata:
  name: onboarding-monthly-snapshot
spec:
  schedule: "0 6 1 * *"                       # 06:00 UTC on day 1 of each month
  concurrencyPolicy: Forbid
  jobTemplate:
    spec:
      template:
        spec:
          restartPolicy: OnFailure
          containers:
            - name: snapshot
              image: litestream/litestream:0.3.13
              command:
                - sh
                - -c
                - |
                  set -e
                  YM=$(date -u +%Y%m)
                  litestream snapshots s3://w3a-onboarding-litestream/onboarding.db | head -2 | tail -1 | \
                    awk '{print $NF}' > /tmp/latest
                  litestream copy s3://w3a-onboarding-litestream/onboarding.db \
                    s3://w3a-onboarding-litestream/monthly/${YM}/onboarding.db
```

## Restore procedure (point-in-time)

Use when SQLite is corrupted, accidentally truncated, or a deploy
introduced a destructive migration. **Always cordon ingress first** so
restored state is not racing in-flight writes.

1. **Declare the incident.** Sev1 if member-facing.
2. **Scale the deployment to zero** to stop writers:
   ```sh
   kubectl -n w3a-prod scale deployment/onboardingd --replicas=0
   kubectl -n w3a-prod wait --for=delete pod -l app=onboardingd --timeout=2m
   ```
3. **Spin up a one-shot restore Job** that mounts the same PVC:
   ```sh
   cat <<'EOF' | kubectl -n w3a-prod apply -f -
   apiVersion: batch/v1
   kind: Job
   metadata:
     generateName: onboarding-restore-
   spec:
     template:
       spec:
         restartPolicy: Never
         containers:
           - name: restore
             image: litestream/litestream:0.3.13
             env:
               - {name: LITESTREAM_ACCESS_KEY_ID, valueFrom: {secretKeyRef: {name: litestream-do, key: access_key_id}}}
               - {name: LITESTREAM_SECRET_ACCESS_KEY, valueFrom: {secretKeyRef: {name: litestream-do, key: secret_access_key}}}
             command:
               - sh
               - -c
               - |
                 set -e
                 mv /data/onboarding.db /data/onboarding.db.broken.$(date -u +%Y%m%dT%H%M%S) || true
                 litestream restore \
                   -o /data/onboarding.db \
                   -timestamp "2026-05-25T14:30:00Z" \
                   s3://w3a-onboarding-litestream/onboarding.db
                 sqlite3 /data/onboarding.db "PRAGMA integrity_check;"
             volumeMounts:
               - {name: data, mountPath: /data}
         volumes:
           - name: data
             persistentVolumeClaim: {claimName: onboarding-data}
   EOF
   ```
   Replace `-timestamp` with your target (omit to restore latest).
4. **Confirm restore success.** The Job logs should end with `ok` from
   `PRAGMA integrity_check`. If it does not, restore from the cross-
   region replica:
   ```sh
   litestream restore -o /data/onboarding.db -timestamp "<ts>" \
     s3://w3a-onboarding-litestream-dr/onboarding.db
   ```
5. **Scale `onboardingd` back up.**
   ```sh
   kubectl -n w3a-prod scale deployment/onboardingd --replicas=3
   kubectl -n w3a-prod rollout status deployment/onboardingd --timeout=5m
   ```
6. **Verify** per the post-deploy checklist in [`deploy.md`](deploy.md).
7. **Audit-log delta.** If the restore moved the database back in time,
   the gap is the data loss window. Calculate it from the restore
   timestamp vs the timestamp of the latest audit row before the
   incident and record it in the incident report.

## Verify integrity (scheduled)

Litestream's `validation-interval: 12h` runs a background integrity
check that compares the live SQLite file against the replica WAL chain.
Failures show up in the sidecar logs as `validation failed`. Surface
these as Sev2 alerts:

```yaml
# In the prometheusrule.yaml (see monitoring.md)
- alert: W3AOnboardingLitestreamValidationFailed
  expr: increase(litestream_validation_total{status="error"}[1h]) > 0
  for: 5m
  labels: {severity: sev2, pager: w3a-onboarding-primary}
  annotations: {summary: "Litestream validation failed — replica may be corrupt"}
```

## Quarterly DR drill

Schedule on the first Wednesday of each quarter. Run against staging,
never prod.

1. Take a known-good staging snapshot timestamp.
2. Apply a controlled "destructive" change (e.g. delete a sample row).
3. Restore from the snapshot following the procedure above.
4. Verify the deleted row is back.
5. Time the run end-to-end and record in the GitOps repo under
   `w3a-foundation/infra/audit/dr-drills/<YYYYQN>.md`.
6. If the run exceeds RTO target (4 h), file a remediation issue
   against the runbook.

## Pager escalation

- Litestream sidecar `CrashLoopBackOff`: Sev2, page L0.
- Validation failures: Sev2, page L0.
- Need-to-restore declared: Sev1, page L0 + L1 (platform for PVC
  operations and S3 access).
- Bucket-region unavailable (DO Spaces sfo3 down): Sev2, fail over to
  cross-region replica per restore procedure, page L1.
- Data loss detected in restore window: Sev1, page L0 + L2 (General
  Counsel).
