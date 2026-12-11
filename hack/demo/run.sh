#!/usr/bin/env bash
# Runs the prober against a local kind cluster through the direct driver.
# Stops both processes on exit. Never touches the default kubeconfig.
set -euo pipefail

cd "$(dirname "$0")/../.."

cluster=access-prober-demo
# The kube-api check needs SelfSubjectReview (Kubernetes 1.28+); older kind
# binaries default to older node images, so pin one. Override with KIND_NODE_IMAGE.
node_image=${KIND_NODE_IMAGE:-kindest/node:v1.33.7}
kubeconfig=tmp/demo.kubeconfig
mkdir -p tmp

if ! kind get clusters 2>/dev/null | grep -qx "$cluster"; then
  kind create cluster --name "$cluster" --image "$node_image" --kubeconfig "$kubeconfig"
else
  kind export kubeconfig --name "$cluster" --kubeconfig "$kubeconfig"
fi

kubectl --kubeconfig "$kubeconfig" create namespace access-prober --dry-run=client -o yaml |
  kubectl --kubeconfig "$kubeconfig" apply -f -

make build-binaries

pids=()
cleanup() {
  for pid in "${pids[@]}"; do
    kill "$pid" 2>/dev/null || true
  done
  wait 2>/dev/null || true
}
trap cleanup EXIT
trap 'exit 0' INT TERM

bin/driver-direct --target "demo=$kubeconfig" &
pids+=($!)
bin/prober --config hack/demo/config.yaml &
pids+=($!)

sleep 5
curl -s localhost:8080/metrics | grep ^access_prober_ || true

echo
echo "Running. Press Ctrl-C to stop."
wait
