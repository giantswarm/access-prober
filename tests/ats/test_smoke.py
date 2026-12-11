"""ATS smoke for the access-prober chart.

app-test-suite (ATS >= 1.0) installs the packaged chart on the job's kind
cluster with `helm upgrade --install --wait` (the namespace and the values
file, helm/access-prober/ci/ci-values.yaml, from .ats/main.yaml) and runs this
file with `pytest -m smoke`: the generated execute-chart-tests job of every
branch build.

The values configure one Teleport backend, `teleport-test`. Its driver cannot
join Teleport from the kind cluster, whose ServiceAccount tokens Teleport does
not trust, and that is the point: the smoke proves the pod is wired and stable
without a backend, so the driver answers the prober (driver up), the probe
fails rather than being skipped, and no container restarts. A join that
succeeds is the deployed test's business, not this one's.

Mark the checks that must hold across a chart upgrade with
@pytest.mark.upgrade once .ats/main.yaml runs the upgrade scenario. The
dependencies are the generated tests/ats/pyproject.toml, owned by
giantswarm/devctl; this file and .ats/main.yaml are the repository's own.
"""

import os
import re
import time
from typing import List

import pykube
import pytest
from pytest_helm_charts.clusters import Cluster
from pytest_helm_charts.k8s.deployment import wait_for_deployments_to_run

NAME = "access-prober"
NAMESPACE = os.environ.get("ATS_RELEASE_NAMESPACE", "default")
BACKEND = "teleport-test"
METRICS_TIMEOUT_SEC = 120

DRIVER_UP = re.compile(r'^access_prober_driver_up\{backend="' + BACKEND + r'"\} 1$', re.MULTILINE)
CHECK_FAILING = re.compile(
    r'^access_prober_check_status\{[^}]*backend="' + BACKEND + r'"[^}]*status="fail"[^}]*\} 1$',
    re.MULTILINE,
)


def _pods(kube_cluster: Cluster) -> List[pykube.Pod]:
    return list(
        pykube.Pod.objects(kube_cluster.kube_client)
        .filter(namespace=NAMESPACE, selector={"app.kubernetes.io/name": NAME})
        .iterator()
    )


def _metrics(kube_cluster: Cluster, pod: pykube.Pod) -> str:
    """GET the pod's /metrics through the API server's pod proxy."""
    resp = kube_cluster.kube_client.get(
        version="v1", url=f"namespaces/{NAMESPACE}/pods/{pod.name}:8080/proxy/metrics"
    )
    resp.raise_for_status()
    return resp.text


@pytest.mark.smoke
def test_api_working(kube_cluster: Cluster) -> None:
    """The kind cluster ATS runs against is reachable."""
    assert kube_cluster.kube_client is not None
    assert len(pykube.Node.objects(kube_cluster.kube_client)) >= 1


@pytest.mark.smoke
def test_deployment_ready(kube_cluster: Cluster) -> None:
    """The prober's Deployment becomes ready."""
    wait_for_deployments_to_run(kube_cluster.kube_client, [NAME], NAMESPACE, 120)


@pytest.mark.smoke
def test_driver_wired_and_pod_stable(kube_cluster: Cluster) -> None:
    """The driver answers the prober, the probe fails without Teleport, and
    nothing restarts."""
    wait_for_deployments_to_run(kube_cluster.kube_client, [NAME], NAMESPACE, 120)
    pods = _pods(kube_cluster)
    assert len(pods) == 1, f"want one {NAME} pod, got {[p.name for p in pods]}"
    pod = pods[0]

    metrics = ""
    deadline = time.monotonic() + METRICS_TIMEOUT_SEC
    while time.monotonic() < deadline:
        metrics = _metrics(kube_cluster, pod)
        if DRIVER_UP.search(metrics) and CHECK_FAILING.search(metrics):
            break
        time.sleep(5)
    wanted = "\n".join(
        line for line in metrics.splitlines() if line.startswith(("access_prober_driver_up", "access_prober_check_status"))
    )
    assert DRIVER_UP.search(metrics), f"driver of {BACKEND} not up within {METRICS_TIMEOUT_SEC}s:\n{wanted}"
    assert CHECK_FAILING.search(metrics), f"no failing probe of {BACKEND} within {METRICS_TIMEOUT_SEC}s:\n{wanted}"

    pod.reload()
    restarts = {s["name"]: s["restartCount"] for s in pod.obj["status"]["containerStatuses"]}
    assert all(n == 0 for n in restarts.values()), f"containers restarted: {restarts}"
