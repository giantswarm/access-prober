# Developing on access-prober

The README's [Develop](../README.md#develop) section lists the `make` targets for the Go code: tests, lint, the two demos and the binaries. This page covers the rest: the images and the Helm chart. How the chart is deployed is in [deployment.md](deployment.md).

## The images

There are two images, both built from binaries cross-compiled into the repository root, as CI does:

- The prober, `giantswarm/access-prober`, from `Dockerfile`. `make build-docker` builds it for the host's architecture.
- The Teleport driver, `giantswarm/access-prober-driver-teleport`, from `drivers/teleport/Dockerfile`, on top of the `tbot-distroless` image. `make build-docker` does not cover it. Build it by hand, with `<arch>` the host's (`amd64` or `arm64`):

  ```
  CGO_ENABLED=0 GOOS=linux GOARCH=<arch> go build -o driver-teleport-linux-<arch> ./cmd/driver-teleport
  docker build -f drivers/teleport/Dockerfile -t access-prober-driver-teleport:dev .
  rm driver-teleport-linux-<arch>
  ```

  The build context is the repository root, so the Dockerfile finds the binary; `docker build` (BuildKit) sets `TARGETOS` and `TARGETARCH` for the host. The image's entrypoint is `/usr/local/bin/driver-teleport`, and `tbot` is at `/usr/local/bin/tbot`.

Both images run as user and group 65532. The chart gives both containers a read-only root file system: the driver writes only below its state directory, and the prober writes nothing.

## The chart

The chart is in `helm/access-prober`. Its templates are covered by [helm-unittest](https://github.com/helm-unittest/helm-unittest) suites in `helm/access-prober/tests/`, which use `ci/ci-values.yaml` as their shared values:

```
helm unittest helm/access-prober
helm lint helm/access-prober -f helm/access-prober/ci/ci-values.yaml
```

`values.schema.json` and the chart's `README.md` are generated from `values.yaml` and never edited by hand. The item shape of `backends` is in the `# @schema` comments above it, and the `# --` comments are the README's descriptions. After changing `values.yaml`, regenerate the schema as the `helm-schema-access-prober` hook in `.pre-commit-config.yaml` describes (`devctl gen precommit`, or the hook's own pipeline with its pinned tools), and run the hooks, which check the schema and rewrite the README:

```
pre-commit run --files helm/access-prober/values.yaml helm/access-prober/values.schema.json
```

### The chart tests in kind

Every branch build runs `execute-chart-tests`: app-test-suite installs the chart on a kind cluster with `helm upgrade --install --wait` and the values of `ci/ci-values.yaml` (see `.ats/main.yaml`), then runs `pytest -m smoke` in `tests/ats`. The backend there cannot join Teleport, so the smoke checks that the Deployment becomes ready, that the driver answers the prober (`access_prober_driver_up` 1) while the probe fails, and that no container restarts.

To run the same locally, build both images, then (with a kubeconfig of its own, so your other contexts stay untouched):

```
kind create cluster --name access-prober-chart --kubeconfig ./kind.kubeconfig
kind load docker-image access-prober:dev access-prober-driver-teleport:dev --name access-prober-chart
helm --kubeconfig ./kind.kubeconfig upgrade --install access-prober helm/access-prober --namespace default --wait \
  -f helm/access-prober/ci/ci-values.yaml \
  --set registry.domain=docker.io \
  --set image.name=library/access-prober --set image.tag=dev \
  --set drivers.teleport.image.name=library/access-prober-driver-teleport --set drivers.teleport.image.tag=dev
(cd tests/ats && KUBECONFIG=../../kind.kubeconfig uv run pytest -m smoke)
kind delete cluster --name access-prober-chart --kubeconfig ./kind.kubeconfig
```

`make build-docker` tags the prober image `access-prober:<version>`; tag it `access-prober:dev` too (`docker tag`), or use that tag above. On kind the `PodMonitor` and the `CiliumNetworkPolicy` are not rendered, as the cluster has neither API.
