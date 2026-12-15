# Dashboard

`grafana/access-prober-dashboard.json` is a Grafana dashboard for the prober's
results. This page describes the series it reads and how to import it.

## The series it reads

The dashboard does not read the prober's metrics directly. It reads recorded
series named `aggregation:access_prober_*`, and it expects two labels on every
one that say where a prober runs: `installation` and `cluster_id`. The filters
"Prober installation" and "Prober cluster" select on them, and the rows of the
status panels end with them.

There are six series:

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

Each one is the prober's metric of the same name without the prefix, and
without the scrape labels (`pod`, `instance` and so on). A recording rule for one of them looks like this;
the others differ only in the metric and its labels:

```yaml
- record: aggregation:access_prober_driver_up
  expr: max by (installation, cluster_id, backend) (access_prober_driver_up)
```

The prober does not set `installation` and `cluster_id`. They have to come from
the scrape configuration.

`access_prober_check_observation` has no recorded series, because the dashboard
does not use it.

## Importing the dashboard

In Grafana, go to Dashboards, then New, then Import, and upload
`grafana/access-prober-dashboard.json`. When asked for the data source, pick the
Prometheus data source that holds these series. When the dashboard already
exists, Grafana says so; choose to overwrite it.

The link "Teleport Exporter" at the top opens the dashboard with the uid
`teleport-exporter`. Remove the link where there is no such dashboard.

The dashboard is edited in Grafana after the import. It is not deployed from
git, so a change made there must be exported back into
`grafana/access-prober-dashboard.json`, or it is lost the next time the file is
imported.

Three things to keep when editing:

- "Check status" and "Backend session" pick one state per row with a chain of
  `or`, worst first. The recorded series drop `pod`, so while the prober's pod
  is replaced two statuses can be 1 at once for about a minute: the old pod's
  last one and the new pod's first. Adding the states up instead shows that
  minute as a number with no value mapping, such as `5` for `pass` plus
  `skipped`.
- The state timelines use the colour mode "Single color" (`fixed`), and the
  value mappings give each state its text and colour. With the colour mode
  "From thresholds" and "Merge equal consecutive values" on, Grafana ignores the
  value mappings and every state shows as one bar labelled `-∞+`.
- The stats in the overview row and "Result age" end in `or vector(-1)`, mapped
  to "no data". Without it a missing series shows in the colour of the lowest
  threshold, which is green.
