#!/usr/bin/env bash
# Runs the prober against the test Teleport cluster through driver-teleport,
# from a developer laptop. Stops both processes on exit. Creates no cluster and
# touches no kubeconfig.
#
# Ports used on 127.0.0.1:
#   8080  prober metrics
#   9090  driver gRPC
#   9091  driver HTTP proxy
#   9092  tbot diagnostics (the driver refuses to start if it is taken)
set -euo pipefail

cd "$(dirname "$0")/../.."

proxy=test.teleport.giantswarm.io
join_token=bot-access-prober-dev
state_dir=$HOME/.local/state/access-prober/teleport-test

if ! command -v tbot >/dev/null 2>&1; then
  echo "tbot is not on PATH. Install tbot and try again." >&2
  exit 1
fi

# The bot's keypair lives in the state directory. This script never creates,
# changes or reads it.
if [ ! -d "$state_dir" ]; then
  echo "State directory $state_dir is missing." >&2
  echo "The bot keypair has to be generated first: see the README section \"Run against the test Teleport cluster\"." >&2
  exit 1
fi

make build-binaries

pids=()
cleanup() {
  for pid in "${pids[@]}"; do
    kill "$pid" 2>/dev/null || true
  done
  wait 2>/dev/null || true
}
trap cleanup EXIT
trap 'exit 0' INT TERM HUP

bin/driver-teleport \
  --proxy-server "$proxy:443" \
  --join-token "$join_token" \
  --state-dir "$state_dir" \
  --target "$proxy" &
driver_pid=$!
pids+=("$driver_pid")
bin/prober --config hack/teleport-dev/config.yaml &
pids+=($!)

# tbot has to join the cluster before a probe can pass. The first probe
# usually fails with "no kubeconfig yet"; the next one, an interval later,
# passes.
echo "Waiting for the first passing probe, up to 90 seconds. A first failure"
echo "with \"no kubeconfig yet\" is expected."
passed=
for _ in $(seq 1 45); do
  if ! kill -0 "$driver_pid" 2>/dev/null; then
    echo "driver-teleport exited; see its message above." >&2
    exit 1
  fi
  if curl -s -m 2 localhost:8080/metrics |
    grep -q '^access_prober_check_status{.*status="pass".*} 1$'; then
    passed=yes
    break
  fi
  sleep 2
done
if [ -z "$passed" ]; then
  echo "No probe has passed after 90 seconds. Current state:" >&2
fi
curl -s -m 2 localhost:8080/metrics |
  grep -E '^access_prober_(check_status|driver_up|backend_state|backend_info)' |
  grep -v ' 0$' || true

echo
echo "Running. Press Ctrl-C to stop."
wait -n || true
echo "driver-teleport or the prober exited; stopping." >&2
exit 1
