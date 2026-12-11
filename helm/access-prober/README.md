# access-prober

Runs backend-neutral access checks against Kubernetes targets through a Teleport driver sidecar per backend and exports the results as Prometheus metrics.

**Homepage:** <https://github.com/giantswarm/access-prober>

## Source Code

* <https://github.com/giantswarm/access-prober>

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| image.name | string | `"giantswarm/access-prober"` | The prober's image, below `registry.domain`. |
| image.tag | string | `""` | The prober's image tag. Empty is the chart's appVersion. |
| registry.domain | string | `"gsoci.azurecr.io"` | The registry of both images. |
| instance | string | `""` | Required. Names this installation, normally after the host cluster (for example `gazelle-cicdprod`). The prober hashes it into the names of the objects it writes on a target, so two installations probing one target do not overwrite each other's. Lowercase letters, digits and dashes. |
| interval | string | `"30s"` | How often each probe runs, a Go duration. |
| timeout | string | `"20s"` | How long one probe may take, a Go duration shorter than `interval`. |
| backends | list | `[]` | Required, at least one. The backends the prober checks through. Each gets a driver sidecar of its `kind`, `teleport` being the only one; see docs/deployment.md for an example item. |
| drivers.teleport.image.name | string | `"giantswarm/access-prober-driver-teleport"` | The Teleport driver's image, below `registry.domain`. It contains tbot. |
| drivers.teleport.image.tag | string | `""` | The Teleport driver's image tag. Empty is the chart's appVersion. |
| drivers.teleport.resources | object | `{"limits":{"cpu":"250m","memory":"384Mi"},"requests":{"cpu":"100m","memory":"192Mi"}}` | Requests and limits of each Teleport driver sidecar, tbot included. |
| resources | object | `{"limits":{"cpu":"100m","memory":"64Mi"},"requests":{"cpu":"25m","memory":"32Mi"}}` | Requests and limits of the prober container. |
| monitoring.enabled | bool | `true` | Render a PodMonitor for the metrics port, when the cluster has the monitoring.coreos.com/v1 API. |
| monitoring.tenant | string | `"giantswarm"` | The `observability.giantswarm.io/tenant` label of the PodMonitor. The Grafana Cloud path reads the series of the default tenant, `giantswarm`. |

## CI values

`ci/ci-values.yaml` holds the values the CI runs need beyond the defaults, `instance` and one backend: the render in app-build-suite, the install on the kind cluster of the chart tests (app-test-suite) and the helm-unittest suites in `tests/`. How to deploy the chart is in [docs/deployment.md](../../docs/deployment.md).
