# Monitoring runbook — Prometheus + Grafana + alerts

How `onboardingd` is observed in production, what it emits, what we
alert on, and who gets paged.

## What the service emits

| Surface | Endpoint | Owner |
|---|---|---|
| Liveness | `GET /v1/onboarding/health` | K8s `livenessProbe`. |
| Readiness | `GET /v1/onboarding/ready` | K8s `readinessProbe`. |
| Structured logs | stdout (`luxfi/log` JSON) | Loki / Promtail scraper. |
| Metrics | `GET /metrics` | Prometheus scrape (see TODO below). |
| Audit log | SQLite `audit_log` table | Read by audit jobs; surfaced to Grafana via the analytics pipeline. |

> **TODO (operator team):** the service does not currently expose
> `/metrics`. Add a `github.com/hanzoai/zip/middleware/prometheus`
> handler in `pkg/handlers/server.go` and a `prometheus.Registry`
> initialised in `cmd/onboardingd/main.go`. The metric names below are
> the contract once that lands — do not rename without updating this
> runbook *and* the Grafana dashboard.

## Metric contract

All metrics are exposed at `:8080/metrics` in Prometheus text format.
Labels are stable across releases.

### HTTP RED metrics (per endpoint)

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `w3a_onboarding_http_requests_total` | counter | `method`, `route`, `status` | Request count by route template (e.g. `/v1/onboarding/applications/:id`). |
| `w3a_onboarding_http_request_duration_seconds` | histogram | `method`, `route` | Latency, with buckets at 5 ms, 10 ms, 25 ms, 50 ms, 100 ms, 250 ms, 500 ms, 1 s, 2.5 s, 5 s, 10 s. |
| `w3a_onboarding_http_requests_in_flight` | gauge | `method`, `route` | Concurrent in-flight requests. |

### State machine metrics

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `w3a_onboarding_state_transitions_total` | counter | `prev`, `next`, `actor_role` | One increment per successful transition. |
| `w3a_onboarding_state_transitions_rejected_total` | counter | `prev`, `next`, `reason` | One increment per rejected transition (state machine `Validate` error). |
| `w3a_onboarding_applications_by_state` | gauge | `state` | Snapshot count of applications per state. Recalculated every 30 s. |

### KMS metrics

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `w3a_onboarding_kms_calls_total` | counter | `op` (`seal`/`open`), `status` (`ok`/`err`) | One increment per call. |
| `w3a_onboarding_kms_call_duration_seconds` | histogram | `op` | Call latency. |

### Audit + webhook metrics

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `w3a_onboarding_audit_writes_total` | counter | `action` | One increment per audit row. |
| `w3a_onboarding_webhook_attempts_total` | counter | `sponsor`, `status_class` (`2xx`/`4xx`/`5xx`/`err`) | One per delivery attempt. |
| `w3a_onboarding_webhook_attempt_duration_seconds` | histogram | `sponsor` | Delivery latency. |

### Database metrics

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `w3a_onboarding_db_open_connections` | gauge | — | `sql.DBStats.OpenConnections`. |
| `w3a_onboarding_db_wait_count` | counter | — | `sql.DBStats.WaitCount`. |
| `w3a_onboarding_db_wait_duration_seconds` | counter | — | `sql.DBStats.WaitDuration`. |
| `w3a_onboarding_db_max_open_connections` | gauge | — | Configured max (currently 1 per the BaseStore single-writer pattern). |

### Build metadata

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `w3a_onboarding_build_info` | gauge (always 1) | `version`, `git_commit`, `go_version` | Set once at boot. Useful for dashboarding the running version. |

## Prometheus scrape configuration

```yaml
# prometheus-config / scrape_configs / -
- job_name: w3a-onboarding
  scrape_interval: 15s
  scrape_timeout: 10s
  kubernetes_sd_configs:
    - role: endpoints
      namespaces:
        names: [w3a-prod, w3a-staging, w3a-dev]
  relabel_configs:
    - source_labels: [__meta_kubernetes_service_label_app]
      action: keep
      regex: onboardingd
    - source_labels: [__meta_kubernetes_endpoint_port_name]
      action: keep
      regex: http
    - source_labels: [__meta_kubernetes_namespace]
      target_label: env
      regex: w3a-(.+)
      replacement: $1
  metric_relabel_configs:
    - source_labels: [__name__]
      action: keep
      regex: w3a_onboarding_.*|process_.*|go_.*
```

If you run kube-prometheus-stack, a `ServiceMonitor` ships with the
Helm chart (`deploy/helm/onboarding/templates/servicemonitor.yaml`)
that produces the same effect.

## Grafana dashboard JSON (basic)

Save as `~/work/w3a/onboarding/runbooks/grafana/w3a-onboarding.json`
once the metrics are emitting. UID: `w3a-onboarding-prod`. Folder:
`W3A`. Datasource: `Prometheus` (default).

```json
{
  "uid": "w3a-onboarding-prod",
  "title": "W3A Onboarding",
  "tags": ["w3a", "onboarding"],
  "timezone": "utc",
  "schemaVersion": 39,
  "refresh": "30s",
  "templating": {
    "list": [
      {
        "name": "env",
        "type": "query",
        "datasource": "Prometheus",
        "query": "label_values(w3a_onboarding_build_info, env)",
        "current": {"text": "prod", "value": "prod"}
      }
    ]
  },
  "panels": [
    {
      "type": "stat",
      "title": "Build",
      "gridPos": {"x": 0, "y": 0, "w": 6, "h": 3},
      "targets": [{"expr": "w3a_onboarding_build_info{env=\"$env\"}", "legendFormat": "{{version}} ({{git_commit}})"}]
    },
    {
      "type": "stat",
      "title": "Requests / sec",
      "gridPos": {"x": 6, "y": 0, "w": 6, "h": 3},
      "targets": [{"expr": "sum(rate(w3a_onboarding_http_requests_total{env=\"$env\"}[1m]))"}]
    },
    {
      "type": "stat",
      "title": "Error rate (5xx)",
      "gridPos": {"x": 12, "y": 0, "w": 6, "h": 3},
      "targets": [{"expr": "sum(rate(w3a_onboarding_http_requests_total{env=\"$env\",status=~\"5..\"}[5m])) / sum(rate(w3a_onboarding_http_requests_total{env=\"$env\"}[5m]))"}],
      "fieldConfig": {"defaults": {"unit": "percentunit", "thresholds": {"steps": [{"color": "green"}, {"value": 0.001, "color": "yellow"}, {"value": 0.01, "color": "red"}]}}}
    },
    {
      "type": "stat",
      "title": "p99 latency (POST /applications)",
      "gridPos": {"x": 18, "y": 0, "w": 6, "h": 3},
      "targets": [{"expr": "histogram_quantile(0.99, sum by (le) (rate(w3a_onboarding_http_request_duration_seconds_bucket{env=\"$env\",route=\"/v1/onboarding/applications\",method=\"POST\"}[5m])))"}],
      "fieldConfig": {"defaults": {"unit": "s"}}
    },
    {
      "type": "timeseries",
      "title": "Request rate by route",
      "gridPos": {"x": 0, "y": 3, "w": 12, "h": 8},
      "targets": [{"expr": "sum by (route, method) (rate(w3a_onboarding_http_requests_total{env=\"$env\"}[1m]))", "legendFormat": "{{method}} {{route}}"}]
    },
    {
      "type": "timeseries",
      "title": "Error rate by route",
      "gridPos": {"x": 12, "y": 3, "w": 12, "h": 8},
      "targets": [{"expr": "sum by (route) (rate(w3a_onboarding_http_requests_total{env=\"$env\",status=~\"5..\"}[5m])) / sum by (route) (rate(w3a_onboarding_http_requests_total{env=\"$env\"}[5m]))", "legendFormat": "{{route}}"}],
      "fieldConfig": {"defaults": {"unit": "percentunit"}}
    },
    {
      "type": "timeseries",
      "title": "p50 / p95 / p99 latency",
      "gridPos": {"x": 0, "y": 11, "w": 12, "h": 8},
      "targets": [
        {"expr": "histogram_quantile(0.50, sum by (le) (rate(w3a_onboarding_http_request_duration_seconds_bucket{env=\"$env\"}[5m])))", "legendFormat": "p50"},
        {"expr": "histogram_quantile(0.95, sum by (le) (rate(w3a_onboarding_http_request_duration_seconds_bucket{env=\"$env\"}[5m])))", "legendFormat": "p95"},
        {"expr": "histogram_quantile(0.99, sum by (le) (rate(w3a_onboarding_http_request_duration_seconds_bucket{env=\"$env\"}[5m])))", "legendFormat": "p99"}
      ],
      "fieldConfig": {"defaults": {"unit": "s"}}
    },
    {
      "type": "stat",
      "title": "Applications by state",
      "gridPos": {"x": 12, "y": 11, "w": 12, "h": 8},
      "targets": [{"expr": "w3a_onboarding_applications_by_state{env=\"$env\"}", "legendFormat": "{{state}}"}]
    },
    {
      "type": "timeseries",
      "title": "State transitions / min",
      "gridPos": {"x": 0, "y": 19, "w": 12, "h": 8},
      "targets": [{"expr": "sum by (prev, next) (rate(w3a_onboarding_state_transitions_total{env=\"$env\"}[5m]))", "legendFormat": "{{prev}} → {{next}}"}]
    },
    {
      "type": "timeseries",
      "title": "KMS call rate + error rate",
      "gridPos": {"x": 12, "y": 19, "w": 12, "h": 8},
      "targets": [
        {"expr": "sum by (op) (rate(w3a_onboarding_kms_calls_total{env=\"$env\"}[1m]))", "legendFormat": "{{op}} total"},
        {"expr": "sum by (op) (rate(w3a_onboarding_kms_calls_total{env=\"$env\",status=\"err\"}[5m]))", "legendFormat": "{{op}} err"}
      ]
    },
    {
      "type": "timeseries",
      "title": "Webhook delivery success",
      "gridPos": {"x": 0, "y": 27, "w": 12, "h": 8},
      "targets": [{"expr": "sum by (status_class) (rate(w3a_onboarding_webhook_attempts_total{env=\"$env\"}[5m]))", "legendFormat": "{{status_class}}"}]
    },
    {
      "type": "timeseries",
      "title": "DB connection wait time",
      "gridPos": {"x": 12, "y": 27, "w": 12, "h": 8},
      "targets": [{"expr": "rate(w3a_onboarding_db_wait_duration_seconds{env=\"$env\"}[5m])", "legendFormat": "wait s/s"}],
      "fieldConfig": {"defaults": {"unit": "s"}}
    }
  ]
}
```

## Alert rules (PrometheusRule)

Save as `deploy/helm/onboarding/templates/prometheusrule.yaml` once the
chart lands.

```yaml
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: w3a-onboarding
  namespace: w3a-prod
spec:
  groups:
    - name: w3a-onboarding.slo
      interval: 30s
      rules:
        # SLO 1: POST /applications success ≥ 99.9% over 1h.
        - alert: W3AOnboardingSubmitErrorRateHigh
          expr: |
            (
              sum(rate(w3a_onboarding_http_requests_total{route="/v1/onboarding/applications",method="POST",status=~"5.."}[1h]))
              /
              sum(rate(w3a_onboarding_http_requests_total{route="/v1/onboarding/applications",method="POST"}[1h]))
            ) > 0.001
          for: 5m
          labels:
            severity: sev2
            pager: w3a-onboarding-primary
          annotations:
            summary: "POST /applications error rate > 0.1% over 1h (SLO breach)"
            runbook: "https://github.com/w3a-foundation/onboarding/blob/main/runbooks/incident-response.md"

        # SLO 2: GET endpoints success ≥ 99.95% over 1h.
        - alert: W3AOnboardingReadErrorRateHigh
          expr: |
            (
              sum(rate(w3a_onboarding_http_requests_total{method="GET",status=~"5.."}[1h]))
              /
              sum(rate(w3a_onboarding_http_requests_total{method="GET"}[1h]))
            ) > 0.0005
          for: 5m
          labels:
            severity: sev2
            pager: w3a-onboarding-primary
          annotations:
            summary: "GET endpoint error rate > 0.05% over 1h (SLO breach)"
            runbook: "https://github.com/w3a-foundation/onboarding/blob/main/runbooks/incident-response.md"

        # KMS error rate > 0.1%.
        - alert: W3AOnboardingKMSErrorRateHigh
          expr: |
            (
              sum(rate(w3a_onboarding_kms_calls_total{status="err"}[5m]))
              /
              sum(rate(w3a_onboarding_kms_calls_total[5m]))
            ) > 0.001
          for: 5m
          labels:
            severity: sev1
            pager: w3a-onboarding-primary
          annotations:
            summary: "KMS error rate > 0.1% — application sealing impacted"
            runbook: "https://github.com/w3a-foundation/onboarding/blob/main/runbooks/incident-response.md#7-kms"

        # DB connection pool saturation > 80%.
        - alert: W3AOnboardingDBPoolSaturation
          expr: |
            (
              w3a_onboarding_db_open_connections
              /
              w3a_onboarding_db_max_open_connections
            ) > 0.8
          for: 10m
          labels:
            severity: sev2
            pager: w3a-onboarding-primary
          annotations:
            summary: "DB connection pool > 80% saturated for 10 min — investigate writer contention"

        # Webhook delivery failure > 5% over 15 min.
        - alert: W3AOnboardingWebhookFailureRateHigh
          expr: |
            (
              sum(rate(w3a_onboarding_webhook_attempts_total{status_class=~"5..|err"}[15m]))
              /
              sum(rate(w3a_onboarding_webhook_attempts_total[15m]))
            ) > 0.05
          for: 10m
          labels:
            severity: sev2
            pager: w3a-onboarding-primary
          annotations:
            summary: "Webhook delivery failure > 5% over 15 min — sponsors may be missing state changes"

        # Service down.
        - alert: W3AOnboardingDown
          expr: up{job="w3a-onboarding"} == 0
          for: 2m
          labels:
            severity: sev1
            pager: w3a-onboarding-primary
          annotations:
            summary: "onboardingd not scraping — service may be down"
            runbook: "https://github.com/w3a-foundation/onboarding/blob/main/runbooks/incident-response.md"

        # Readiness flapping.
        - alert: W3AOnboardingReadinessFlapping
          expr: |
            changes(kube_pod_container_status_ready{namespace="w3a-prod",container="onboardingd"}[10m]) > 4
          for: 5m
          labels:
            severity: sev2
            pager: w3a-onboarding-primary
          annotations:
            summary: "onboardingd readiness flapping — JWKS, store, or KMS likely intermittent"

        # JWKS stale.
        - alert: W3AOnboardingJWKSStale
          expr: |
            # exposed via /ready; scrape via blackbox exporter if not metric'd
            probe_jwks_age_seconds{instance="https://onboarding.w3a.foundation/v1/onboarding/ready"} > 7200
          for: 10m
          labels:
            severity: sev2
            pager: w3a-onboarding-primary
          annotations:
            summary: "JWKS cache > 2h stale — refresh failing or IAM unreachable"
```

## On-call paging policy

| Severity | When paged | Channel | Mute |
|---|---|---|---|
| Sev1 | Always, 24/7 | PagerDuty → phone + Slack | Never. |
| Sev2 | Business hours immediately; overnight within 1 h | PagerDuty → Slack (mobile push during business hours) | Snooze 1 h max during a related Sev1 investigation. |
| Sev3 | Log to backlog | Slack `#w3a-oncall` | n/a |
| Sev4 | Backlog | GitHub issue | n/a |

PagerDuty service routing:

- `severity: sev1` → service `w3a-onboarding-primary`, urgency High
- `severity: sev2` → service `w3a-onboarding-primary`, urgency Low
- everything else → Slack only

> TODO (operator team): wire the PagerDuty integration in
> Alertmanager (`alertmanager.yaml`) routing by the `pager` label.

## Cross-references

- Incident response: [`incident-response.md`](incident-response.md)
- Capacity context for thresholds: [`capacity-planning.md`](capacity-planning.md)
- Architecture: [`../README.md`](../README.md)

## Pager escalation

Alerts page L0 by default. L0 escalates to L1 (cluster / KMS) or L2
(General Counsel, on data exposure) per
[`incident-response.md`](incident-response.md).
