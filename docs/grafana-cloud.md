# Grafana Cloud

The access prober has a dashboard in Grafana Cloud. This page describes how the
prober's series get there and how to import the dashboard.

## How the series arrive

The prober is scraped on the host cluster into the installation's Mimir, in the
tenant `giantswarm`. Recording rules in `giantswarm/prometheus-rules`, in the
file
`helm/prometheus-rules/templates/platform/shield/recording-rules/access-prober.grafana-cloud.rules.yml`,
turn the prober's series into `aggregation:access_prober_*` series. The rules
carry the label `giantswarm.io/remote-write-target: grafana-cloud`. A Prometheus
on each management cluster forwards only `aggregation:` series carrying that
label to Grafana Cloud. The raw `access_prober_check_observation` series is not
sent.

Six series arrive. Every one also carries `installation`, `cluster_id`,
`cluster_type`, `customer`, `pipeline`, `provider` and `region`.

- `aggregation:access_prober_check_status` has `backend`, `target`,
  `target_kind`, `target_source`, `client_kind`, `client_version`, `check` and
  `status` (`pass`, `fail`, `unsupported` or `skipped`). The value is 1 for the
  current status and 0 for the others.
- `aggregation:access_prober_check_duration_seconds` and
  `aggregation:access_prober_check_last_run_timestamp_seconds` have the same
  labels without `status`.
- `aggregation:access_prober_backend_state` has `backend` and `state`
  (`healthy`, `unreachable`, `rejected` or `unknown`). The value is 1 for the
  current state.
- `aggregation:access_prober_driver_up` has `backend`.
- `aggregation:access_prober_backend_info` has `backend`, `backend_kind`,
  `driver_version`, `component` and `version`.

## Importing the dashboard

In Grafana Cloud, go to Dashboards, then New, then Import, and upload
`grafana/access-prober-dashboard.json`. When asked for the data source, pick the
Prometheus data source that the Teleport dashboard uses. When the dashboard
already exists, Grafana says so; choose to overwrite it.

The dashboard is edited in Grafana Cloud after the import. It is not deployed
from git, so a change made there must be exported back into
`grafana/access-prober-dashboard.json`, or it is lost the next time the file is
imported.

Two things to keep when editing:

- The state timelines use the colour mode "Single color" (`fixed`), and the
  value mappings give each state its text and colour. With the colour mode
  "From thresholds" and "Merge equal consecutive values" on, Grafana ignores the
  value mappings and every state shows as one bar labelled `-∞+`.
- The stats in the overview row and "Result age" end in `or vector(-1)`, mapped
  to "no data". Without it a missing series shows in the colour of the lowest
  threshold, which is green.
