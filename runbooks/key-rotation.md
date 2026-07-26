# Key rotation runbook — KMS, JWKS, HMAC

Three independent secrets keep the onboarding service running. They
rotate on different cadences, by different actors, with different blast
radii. Treat them separately — do not combine rotations into one event.

## Inventory

| Secret | Holder | Touches | Cadence | On-incident action |
|---|---|---|---|---|
| W3A onboarding KEK (`w3a/onboarding/kek`) | Hanzo KMS | Wraps every per-application CEK. | Annual minimum; on suspected compromise: immediate. | Generate new version, re-wrap all CEKs, audit, notify GC. |
| Per-application CEK | In-row (wrapped) | Encrypts one application's material. | No global rotation. Implicitly rotates on each application's seal — every new application gets a fresh CEK. | If an individual CEK is suspected compromised: rotate that application's row only (see below). |
| JWKS signing keys | Hanzo IAM | Signs reviewer-tier JWTs (RS256). | IAM-managed; W3A consumes the published JWKS. Overlap window 24 h. | Trigger IAM key rotation, then bounce onboarding pods to drop the JWKS cache. |
| `ONBOARDING_HMAC_SECRET` | KMS at `w3a/onboarding/hmac_applicant_b64` | Signs applicant-tier JWTs (HS256). | Annual; or on compromise. | Invalidates outstanding applicant tokens — see Procedure A below. |
| `ONBOARDING_SUBMIT_HMAC` | KMS at `w3a/onboarding/hmac_submit_b64` | Anti-spam HMAC on `POST /applications`. | Annual; or on compromise. | Public clients (sponsor portals) must update their signing key — coordinate roll. |

**Why CEK has no global rotation:** the CEK is per-application by
construction (see `pkg/kms/kms.go` — fresh 32-byte CEK generated on every
`Seal`). Rotating the KEK re-wraps every CEK but does not re-encrypt the
ciphertext, which is the point — crypto-shred a single application by
deleting its row (or revoke the entire dataset by revoking the KEK).

## Why we rotate

- **KEK:** annual rotation limits the lifetime of any single wrapping
  key. NIST SP 800-57 baseline for symmetric KEKs. On a confirmed or
  suspected compromise, immediate rotation reduces exposure window;
  combined with KEK revocation it provides crypto-shred.
- **JWKS:** IAM rotates on its own schedule; we follow. Overlap means
  both old and new public keys serve the JWKS document for 24 h so any
  in-flight token issued under the old key still validates until natural
  expiry.
- **HMAC (applicant):** rotation invalidates outstanding applicant
  tokens — applicants would need to re-submit, which is operationally
  expensive. Schedule rotations during low-application-rate windows or
  use the dual-key procedure below.
- **HMAC (submit):** sponsor portals sign their submit requests; rotating
  this secret without notice breaks every sponsor's submit flow. Always
  use the dual-key (old + new) overlap procedure.

## Procedure A — Annual KEK rotation

Performed by the Platform on-call (L1) in coordination with the
Onboarding squad lead (L0). Schedule annually on the first Tuesday of
the month following the deploy anniversary; announce 14 days in advance
in `#w3a-onboarding-deploys`.

1. **Pre-checks.**
   ```sh
   # Confirm current KEK version (what every wrapped CEK is stamped with).
   kubectl -n w3a-prod exec deploy/onboardingd -- env | grep ONBOARDING_KEK_VERSION
   # Confirm KMS is reachable.
   kms get w3a/onboarding/kek | base64 -d | wc -c        # → 32
   ```

2. **Generate the new KEK as the next version.** Hanzo KMS supports
   versioned secrets — bumping creates `version 2` while `version 1`
   stays unwrappable.
   ```sh
   head -c 32 /dev/urandom | base64 | kms put w3a/onboarding/kek --bump-version
   kms versions w3a/onboarding/kek                       # → [1, 2]
   ```

3. **Roll the service to the new version, with dual-version support.**
   The service's `kms.NewSealer(kmsGetter, kekVersion)` constructor
   takes a single `kekVersion`; rotation requires a binary that can
   *unwrap with either version while sealing with the new one*.
   Confirm the running binary supports dual-version unwrap (the
   `kmsGetter` honours `key_version` on the wrapped CEK row); if not,
   ship that capability in a prior patch release before proceeding.
   ```sh
   kubectl -n w3a-prod set env deployment/onboardingd ONBOARDING_KEK_VERSION=2
   kubectl -n w3a-prod rollout status deployment/onboardingd --timeout=5m
   ```

4. **Re-wrap every existing CEK under the new KEK.** Run the
   re-wrap utility as a one-shot Job in-cluster (do not run against the
   prod DB from a developer laptop):
   ```sh
   kubectl -n w3a-prod create job --from=cronjob/onboarding-rewrap-keks rewrap-$(date -u +%Y%m%dT%H%M%S)
   kubectl -n w3a-prod logs -f job/rewrap-<ts>
   ```
   The utility iterates every row in `applications`, unwraps the CEK
   under the version stamped on the row, re-wraps under version 2,
   updates `material_wrapped_cek` and `material_key_version` in a single
   transaction, and writes one audit row per re-wrap.

5. **Verify.**
   ```sh
   kubectl -n w3a-prod exec deploy/onboardingd -- sqlite3 /data/onboarding.db \
     "SELECT material_key_version, COUNT(*) FROM applications GROUP BY 1;"
   # → all rows show key_version=2
   ```

6. **Revoke the old KEK version.** Only after re-wrap is verified.
   ```sh
   kms revoke w3a/onboarding/kek --version 1
   kms versions w3a/onboarding/kek                       # → [2]
   ```

7. **Audit log generation.** The re-wrap job writes one audit row per
   application; export the period to satisfy SOC-2 / quarterly review:
   ```sh
   kubectl -n w3a-prod exec deploy/onboardingd -- sqlite3 /data/onboarding.db \
     "SELECT created_at, application_id, action FROM audit_log WHERE action='kms_rewrap' AND created_at >= datetime('now','-1 day');" \
     > rewrap-audit-$(date -u +%Y%m%d).txt
   ```

8. **Announce completion.** Post in `#w3a-onboarding-deploys` and update
   the rotation log in the GitOps repo
   (`w3a-foundation/infra/audit/kek-rotations.md`).

> TODO (operator team): the re-wrap utility (`cmd/rewrap-keks/`) is not
> yet implemented in this repo. Until it lands, KEK rotation requires a
> manual one-off script; do not attempt the first rotation without one.

## Procedure B — JWKS rotation (IAM-managed)

The signing keys for reviewer-tier JWTs are owned by Hanzo IAM at
`iam.w3a.foundation`. We are the consumer.

1. **IAM admin** triggers key rotation at IAM
   (`iam.w3a.foundation` → Apps → `w3a-onboarding` → Signing Keys →
   Rotate). New key is published in the JWKS document alongside the old
   one. Overlap window: 24 h (IAM-configured).
2. **Wait for cache refresh.** The onboarding `Verifier` refreshes the
   JWKS every `RefreshInterval` (default 1 h). The new key will appear
   in the cache automatically within that window.
3. **Force a refresh (optional, if waiting is unacceptable).** Bounce
   the pods:
   ```sh
   kubectl -n w3a-prod rollout restart deployment/onboardingd
   kubectl -n w3a-prod rollout status deployment/onboardingd --timeout=5m
   ```
4. **Verify.**
   ```sh
   curl -s https://onboarding.w3a.foundation/v1/onboarding/ready | jq '.jwks_age_s'
   # → small integer (< 60 immediately after restart)
   ```
5. **After 24 h overlap window**, IAM removes the old key from the JWKS
   document. No action required on the onboarding side.

If a reviewer reports a `401 invalid bearer: kid not found` *after* the
overlap window expires, their token was issued under the old signing key
and never refreshed — they should re-authenticate at
`iam.w3a.foundation`. Do not extend the overlap window.

## Procedure C — `ONBOARDING_HMAC_SECRET` rotation (applicant tokens)

This signs applicant-tier JWTs (HS256). Rotation invalidates outstanding
applicant tokens. Outstanding tokens are valid for the lifetime of the
application (until terminal state) — be deliberate about timing.

**Two-step dual-secret rotation** (preferred when there are live
applicant tokens):

1. **Pre-roll: ship a binary that accepts two HMAC secrets at once.**
   Add `ONBOARDING_HMAC_SECRET_OLD` to the verifier's accept-list while
   `ONBOARDING_HMAC_SECRET` becomes the sign-with key.

   > TODO (operator team): dual-secret support is not yet in `pkg/auth`.
   > Until then, plan rotations during low-application windows or after
   > the bulk of in-flight applications have reached a terminal state.

2. **Roll forward.**
   ```sh
   # Promote new → primary; old → accept-only.
   head -c 32 /dev/urandom | base64 | kms put w3a/onboarding/hmac_applicant_b64_new
   kms copy w3a/onboarding/hmac_applicant_b64 w3a/onboarding/hmac_applicant_b64_old
   kms copy w3a/onboarding/hmac_applicant_b64_new w3a/onboarding/hmac_applicant_b64
   kubectl -n w3a-prod rollout restart deployment/onboardingd
   ```
3. **After all outstanding applicant tokens have expired** (max lifetime
   of an active application is bounded by the state machine — track
   completions in the audit log), retire the old:
   ```sh
   kms delete w3a/onboarding/hmac_applicant_b64_old
   ```

**Single-step rotation** (use only on confirmed compromise — see
Procedure E):

```sh
head -c 32 /dev/urandom | base64 | kms put w3a/onboarding/hmac_applicant_b64
kubectl -n w3a-prod rollout restart deployment/onboardingd
```
All outstanding applicant tokens become invalid; applicants whose
applications are mid-flight must re-authenticate via re-submission or
GC manual intervention.

## Procedure D — `ONBOARDING_SUBMIT_HMAC` rotation (public submit)

This is the secret sponsor portals use to sign `POST /applications`
requests. Always use dual-secret overlap.

1. Generate a new secret and distribute to every sponsor portal (out of
   band — sponsor security contact via signed email):
   ```sh
   head -c 32 /dev/urandom | base64 | kms put w3a/onboarding/hmac_submit_b64_new
   ```
2. Ship a binary that accepts either old or new on `POST /applications`
   for a defined cutover window (default 14 days).

   > TODO (operator team): the submit handler currently accepts a single
   > HMAC. Add dual-secret support before the next rotation.

3. After the cutover window, promote new → primary, retire old:
   ```sh
   kms copy w3a/onboarding/hmac_submit_b64_new w3a/onboarding/hmac_submit_b64
   kms delete w3a/onboarding/hmac_submit_b64_new
   kubectl -n w3a-prod rollout restart deployment/onboardingd
   ```
4. Notify sponsors in writing that the old secret is retired.

## Procedure E — Emergency rotation (suspected key compromise)

Trigger conditions:

- A KMS key was logged in plaintext anywhere outside KMS (shell history,
  chat transcript, screen recording, error log).
- An IAM JWKS private key may have been exposed.
- A KMS service-account credential was leaked.
- An audit log shows KMS unwrap calls from an unexpected client / IP.

**First 30 minutes:**

| Step | Owner | Action |
|---|---|---|
| 1 | L0 | Page L1 (platform) and L2 (General Counsel). |
| 2 | L1 | Revoke the suspect key in KMS *immediately*: `kms revoke <path> --version <n> --reason "suspected compromise"`. |
| 3 | L1 | Generate replacement: `head -c 32 /dev/urandom \| base64 \| kms put <path>`. |
| 4 | L0 | If KEK: run the re-wrap utility (Procedure A step 4). If HMAC: roll the deployment (Procedure C single-step). If JWKS: IAM admin rotates and bounces. |
| 5 | L0 | Redeploy: `kubectl -n w3a-prod rollout restart deployment/onboardingd`. |
| 6 | L0 + L1 | Verify: `curl /ready` returns 200; existing applications still openable (test by sampling one row via the audit log). |
| 7 | L0 | Export the audit log for the exposure window: every KMS unwrap call, every authentication, every state transition. |
| 8 | L2 | Decide notification scope per CHARTER §8 — General Counsel determines whether members must be informed. |

**First 24 hours:**

- Draft an incident report and file it under `audit/incidents/` in the
  GitOps repo (`w3a-foundation/infra`).
- Post-mortem with root cause + remediation (see
  [`incident-response.md`](incident-response.md) for the template).

**First 72 hours:**

- Submit the post-mortem to the General Counsel and the Coordination
  Committee per Charter §8.

## Audit log

Every rotation event MUST appear in two places:

1. The KMS audit log (automatic — KMS logs every put / get / revoke /
   bump-version).
2. The GitOps rotation log at `w3a-foundation/infra/audit/`:
   - `kek-rotations.md` — date, operator, prior version, new version,
     re-wrap job id, verification output.
   - `jwks-rotations.md` — date, IAM admin, prior kid, new kid.
   - `hmac-rotations.md` — date, operator, secret name, rotation type
     (scheduled / emergency), cutover window.

The KMS audit log is the system of record; the GitOps log is the human-
narrative companion.

## Pager escalation

- Routine scheduled rotation: no page. Notification in
  `#w3a-onboarding-deploys`.
- Rotation failure (re-wrap job exits non-zero, post-rotation `/ready`
  returns 503): page L0 immediately, Sev2.
- Emergency rotation: page L0, L1, L2 simultaneously, Sev1. See
  [`incident-response.md`](incident-response.md).
