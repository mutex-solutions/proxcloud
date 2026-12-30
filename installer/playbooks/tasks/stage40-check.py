#!/usr/bin/env python3
"""Read-only Stage 40 observations on the selected management server, not a promotion decision."""
import json
import re
import subprocess
import sys
import time


DB = "proxcloud-pg"
CNPG = "postgresql.cnpg.io/v1"
OPERATOR = "cnpg-cloudnative-pg"
SELECTOR = {"app.kubernetes.io/name": "cloudnative-pg", "app.kubernetes.io/instance": "cnpg"}
QUERY = """SELECT json_build_object(
    'recovery', pg_is_in_recovery(), 'limit', current_setting('max_connections'),
    'commit', current_setting('synchronous_commit'), 'sync', current_setting('synchronous_standby_names'),
    'senders', (SELECT json_agg(json_build_object('name', application_name, 'ip', host(client_addr),
        'state', state, 'sync', sync_state)) FROM pg_stat_replication))"""


class NotReady(Exception):
    pass


def require(condition, message):
    if not condition:
        raise NotReady(message)


def kubectl(namespace, *args):
    result = subprocess.run(["k3s", "kubectl", "-n", namespace, *args], timeout=15,
                            stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, check=True)
    return json.loads(result.stdout)


def ready(obj):
    condition, = [c for c in obj["status"]["conditions"] if c["type"] == "Ready"]
    require(condition["status"] == "True" and not obj["metadata"].get("deletionTimestamp"), "not ready or deleting")
    # observedGeneration is optional in the pinned CRD. Never substitute it for live PostgreSQL checks.
    if "observedGeneration" in condition:
        require(condition["observedGeneration"] == obj["metadata"]["generation"], "stale Ready condition")


def owned(obj, namespace, uid):
    meta = obj["metadata"]
    owner, = [r for r in meta["ownerReferences"] if r.get("controller") is True]
    require(meta["namespace"] == namespace and meta["uid"] and not meta.get("deletionTimestamp")
            and owner["apiVersion"] == CNPG and owner["kind"] == "Cluster"
            and owner["uid"] == uid and owner["name"] == DB, "wrong owner or terminating resource")


def membership(namespace, mode):
    cluster = kubectl(namespace, "get", "clusters.postgresql.cnpg.io", DB, "-o", "json")
    meta, spec, status = cluster["metadata"], cluster["spec"], cluster["status"]
    require(meta["namespace"] == namespace and meta["name"] == DB and meta["uid"] and meta["generation"] > 0,
            "unexpected database identity")
    ready(cluster)
    primary = status["currentPrimary"]
    require(spec["instances"] == status["instances"] == status["readyInstances"] == 3
            and primary == status["targetPrimary"], "need three ready instances and a stable primary")
    if mode == "ready":
        pg = spec["postgresql"]
        policy = pg["synchronous"]
        require(policy["method"] == "any" and type(policy["number"]) is int and policy["number"] == 1
                and policy["dataDurability"] == "required" and policy["failoverQuorum"] is True
                and pg["parameters"]["max_connections"] == "300" and spec["primaryUpdateMethod"] == "switchover",
                "wrong CNPG synchronous policy, update method or connection limit")
    elif mode == "released":
        require(not spec["postgresql"].get("synchronous") and spec["postgresql"]["parameters"]["max_connections"] == "300",
                "wait for the three-instance rollback settings")
    rows = kubectl(namespace, "get", "pods", "-l", f"cnpg.io/cluster={DB},cnpg.io/podRole=instance", "-o", "json")["items"]
    pods = {}
    for pod in rows:
        owned(pod, namespace, meta["uid"])
        ready(pod)
        name = pod["metadata"]["name"]
        require(re.fullmatch(DB + r"-[0-9]+", name), "unknown database pod")
        pods[name] = (pod["metadata"]["uid"], pod["spec"]["nodeName"], pod["status"]["podIP"])
    healthy = status["instancesStatus"]["healthy"]
    require(len(rows) == len(pods) == len(healthy) == 3 and primary in pods and set(healthy) == pods.keys()
            and all(len(set(column)) == 3 and all(column) for column in zip(*pods.values())),
            "expected three distinct healthy pods on separate nodes")
    return (meta["uid"], meta["generation"], status["currentPrimaryTimestamp"], primary, pods)


def quorum(namespace, uid, primary, candidates):
    obj = kubectl(namespace, "get", "failoverquorums.postgresql.cnpg.io", DB, "-o", "json")
    owned(obj, namespace, uid)
    status = obj["status"]
    require(obj["apiVersion"] == CNPG and obj["kind"] == "FailoverQuorum" and obj["metadata"]["name"] == DB
            and status["primary"] == primary and status["method"].lower() == "any"
            and type(status["standbyNumber"]) is int and status["standbyNumber"] == 1
            and len(status["standbyNames"]) == len(candidates) and set(status["standbyNames"]) == candidates,
            "promotion quorum does not match the live primary")


def database(namespace, mode="ready"):
    require(mode in ("ready", "streaming", "released"), "unknown Stage 40 check")
    started = time.monotonic()
    before = membership(namespace, mode)
    uid, _, _, primary, pods = before
    # Query the primary last. A label or desired settings alone never qualify a standby.
    for name in sorted(pods, key=lambda n: n == primary):
        pg = kubectl(namespace, "exec", name, "-c", "postgres", "--", "psql", "-XAtw", "-v", "ON_ERROR_STOP=1",
                     "-d", "postgres", "-c", QUERY)
        require(pg["recovery"] is (name != primary), "unexpected recovery state")
        if mode != "streaming":
            require(pg["limit"] == "300" and pg["commit"] in ("on", "remote_apply"),
                    "effective max_connections or synchronous_commit not ready")
    senders = pg["senders"]
    require(len(senders) == 2 and {s["name"] for s in senders} == pods.keys() - {primary}
            and all(s["state"] == "streaming" and s["ip"] == pods[s["name"]][2] for s in senders),
            "both current standbys must be streaming")
    if mode == "released":
        require(not pg["sync"].strip() and all(s["sync"] == "async" for s in senders), "synchronous policy still active")
    if mode == "ready":
        match = re.fullmatch(r"ANY\s+1\s*\(([^()]+)\)", pg["sync"].strip(), re.I)
        require(match and all(s["sync"] in ("quorum", "async") for s in senders), "expected ANY 1 replication")
        candidates = {s["name"] for s in senders if s["sync"] == "quorum"}
        names = [value.strip().strip('"') for value in match[1].split(",")]
        require(candidates and len(names) == len(candidates) and set(names) == candidates, "no consistent quorum standby")
        quorum(namespace, uid, primary, candidates)
    require(before == membership(namespace, mode) and time.monotonic() - started <= 60,
            "database changed or observation expired during collection")


def operator():
    ns = "cnpg-system"
    deployment = kubectl(ns, "get", "deployment", OPERATOR, "-o", "json")
    spec, status = deployment["spec"], deployment["status"]
    require(status["observedGeneration"] == deployment["metadata"]["generation"]
            and spec["replicas"] == status["updatedReplicas"] == status["readyReplicas"] == status["availableReplicas"] == 2
            and spec["selector"] == {"matchLabels": SELECTOR}, "CNPG operator rollout incomplete")
    rules = spec["template"]["spec"]["affinity"]["podAntiAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"]
    require(any(r["topologyKey"] == "kubernetes.io/hostname" and r["labelSelector"] == spec["selector"] for r in rules),
            "operator lacks mandatory host spread")
    selector = ",".join(f"{k}={v}" for k, v in SELECTOR.items())
    pods = kubectl(ns, "get", "pods", "-l", selector, "-o", "json")["items"]
    require(len(pods) == len({pod["spec"]["nodeName"] for pod in pods}) == 2, "need two operator nodes")
    for pod in pods:
        ready(pod)
    pdb = kubectl(ns, "get", "pdb", OPERATOR, "-o", "json")
    require(pdb["spec"]["minAvailable"] == 1 and pdb["spec"]["selector"] == spec["selector"]
            and pdb["status"]["observedGeneration"] == pdb["metadata"]["generation"]
            and pdb["status"]["currentHealthy"] == pdb["status"]["expectedPods"] == 2,
            "operator disruption budget not ready")


if __name__ == "__main__":
    try:
        mode, ns = sys.argv[1:]
        if mode == "operator":
            operator()
        else:
            database(ns, mode)
    except NotReady as exc:
        sys.exit(str(exc))
    except (KeyError, ValueError, TypeError, AttributeError, OSError, subprocess.SubprocessError):
        sys.exit("Stage 40: incomplete CNPG evidence or failed kubectl/psql read")
