#!/usr/bin/env python3
"""make gateway-move, on a management server: the portal and the controllers of every managed Kubernetes cluster go to
another address of the same gateway. KUBECONFIG names the services cluster; `k3s kubectl` is the management cluster.

One line per cluster and controller: moved, ok (nothing to do) or FAILED. A run that was cut short is run again: it does
what is left. Credentials are never printed: an error about a Secret says only which one it was.
"""
import argparse
import base64
import json
import os
import re
import secrets
import subprocess
import sys
import tempfile
import time

SECOND = float(os.environ.get("GATEWAY_MOVE_SECOND", "1"))  # the tests wait less
MANAGED = "app.kubernetes.io/managed-by"
# On the controller's Secret and, for the same change, on the pods that started after it.
APPLIED = "proxcloud.io/gateway-url"
# Any HTTP answer will do: the certificate was checked before it, and the gateway refuses a caller without a credential.
PROBE = """umask 077; printf '%s\\n' "$CA" > /tmp/ca.crt; export SSL_CERT_FILE=/tmp/ca.crt
out=$(wget -T 10 -O /dev/null "$URL/" 2>&1) && exit 0
echo "$out"; case "$out" in *"server returned error: HTTP/"*) exit 0;; esac; exit 1"""
RESTRICTED = {"allowPrivilegeEscalation": False, "readOnlyRootFilesystem": True, "capabilities": {"drop": ["ALL"]}}


class Failed(Exception):
    pass


def dig(obj, *keys):
    for key in keys:
        obj = obj.get(key) if isinstance(obj, dict) else None
    return obj


def kubectl(*args, stdin="", quiet=False, limit=60, tool=("kubectl",)):
    env = {k: v for k, v in os.environ.items() if k != "KUBECONFIG"} if tool[0] == "k3s" else None
    try:
        p = subprocess.run([*tool, *args], input=stdin, capture_output=True, text=True, timeout=limit, env=env)
    except subprocess.TimeoutExpired:
        raise Failed(f"kubectl {args[0]} did not end in {limit} seconds") from None
    if p.returncode:
        raise Failed("it was refused, or changed meanwhile" if quiet else f"kubectl {args[0]}: {p.stderr.strip()[-400:]}")
    return p.stdout


def management(*args, **kw):
    return kubectl(*args, tool=("k3s", "kubectl"), **kw)


def get(*args, run=kubectl):
    return json.loads(run("get", *args, "-o", "json"))


def until(seconds, what, check):
    end = time.monotonic() + seconds * SECOND
    while True:
        got = check()
        if got:
            return got
        if time.monotonic() > end:
            raise Failed(f"{what} after {seconds} seconds")
        time.sleep(3 * SECOND)


class Move:
    def __init__(self, url, probe_image, pause_image):
        self.url, self.probe_image, self.pause_image = url, probe_image, pause_image
        self.trusted = {}

    def probe(self, ca):
        """The new address answers from inside the services cluster with a certificate that this CA signed."""
        ca = (ca or "").strip()
        if "BEGIN CERTIFICATE" not in ca:
            raise Failed("its Secret holds no certificate of the gateway's authority")
        if ca not in self.trusted:
            name = "gateway-probe-" + secrets.token_hex(4)
            kubectl("create", "-f", "-", stdin=json.dumps({
                "apiVersion": "v1", "kind": "Pod", "metadata": {"name": name, "namespace": "default"},
                "spec": {"restartPolicy": "Never", "activeDeadlineSeconds": 180, "automountServiceAccountToken": False,
                         "enableServiceLinks": False, "securityContext": {
                             "runAsNonRoot": True, "runAsUser": 10001, "seccompProfile": {"type": "RuntimeDefault"}},
                         "volumes": [{"name": "tmp", "emptyDir": {}}],
                         "containers": [{"name": "probe", "image": self.probe_image, "command": ["sh", "-c", PROBE],
                                         "env": [{"name": "CA", "value": ca}, {"name": "URL", "value": self.url}],
                                         "securityContext": RESTRICTED, "resources": {"requests": {"cpu": "10m", "memory": "16Mi"}},
                                         "volumeMounts": [{"name": "tmp", "mountPath": "/tmp"}]}]}}))
            try:
                phase = until(200, f"pod default/{name} has not ended", lambda: {"Succeeded": "yes", "Failed": "no"}.get(
                    dig(get("pod", name, "-n", "default"), "status", "phase")))
                self.trusted[ca] = "" if phase == "yes" else kubectl("logs", name, "-n", "default").strip()[-400:] or "no answer"
            except Failed as e:
                self.trusted[ca] = str(e)
            finally:
                kubectl("delete", "pod", name, "-n", "default", "--wait=false", "--ignore-not-found")
        if self.trusted[ca]:
            raise Failed(f"{self.url} does not answer the services cluster with a certificate it trusts: {self.trusted[ca]}")

    def portal(self, namespace):
        """New clusters, and the console's "Enable load balancer controller", get the address the portal names."""
        def named():
            containers = dig(get("deployment", "proxcloud-api", "-n", namespace, run=management), "spec", "template", "spec", "containers")
            return {e["name"]: e.get("value") for c in containers if c["name"] == "api" for e in c.get("env", [])}
        env = named()
        old = env.get("PROXCLOUD_CSI_GATEWAY_URL") or ""
        self.probe_image = self.probe_image or env.get("PROXCLOUD_LB_CONTROLLER_IMAGE")
        if not old or not self.probe_image:
            raise Failed("the portal runs no gateway")
        gateway = dig(get("applications.argoproj.io", "proxcloud", "-n", "argocd", run=management),
                      "spec", "source", "helm", "valuesObject", "api", "csiGateway") or {}
        if gateway.get("url") != self.url:
            # Only the authority's certificate: the Secret holds the listener's key too.
            self.probe(base64.b64decode(management("get", "secret", "proxcloud-csi-gateway-tls", "-n", namespace, "-o",
                                                   r"jsonpath={.data.ca\.crt}")).decode())
            path = "/spec/source/helm/valuesObject/api/csiGateway"
            hosts = [h for h in dict.fromkeys([*(gateway.get("extraHosts") or []), host(gateway.get("url") or old)]) if h != host(self.url)]
            management("patch", "applications.argoproj.io", "proxcloud", "-n", "argocd", "--type=json", "-p", json.dumps([
                {"op": "test", "path": path, "value": gateway}, {"op": "add", "path": path + "/url", "value": self.url},
                {"op": "add", "path": path + "/extraHosts", "value": hosts}]))
        until(900, "the portal's Deployment has not got the address", lambda: named().get("PROXCLOUD_CSI_GATEWAY_URL") == self.url)
        management("rollout", "status", "deployment/proxcloud-api", "-n", namespace, "--timeout=60m", limit=3700)
        return "ok" if old == self.url else "moved"

    def volumes(self, c):
        """The proxmox-csi controller reads its Secret at start: change the address in it, then restart the controller."""
        name, ns = c["csi"]["secretName"], c["ns"]
        secret = get("secret", name, "-n", ns)
        meta = secret["metadata"]
        if dig(meta, "labels", MANAGED) != "proxcloud":
            raise Failed(f"Secret {name} is not the portal's")
        try:
            config = json.loads(base64.b64decode(secret["data"]["config.yaml"]))
            cluster, = config["clusters"]
            if not cluster["token_secret"] or not re.fullmatch(r"https://[^/]+/api2/json", cluster["url"]):
                raise ValueError
            ca = base64.b64decode(secret["data"]["ca.crt"]).decode()
        except (KeyError, TypeError, ValueError):
            raise Failed(f"Secret {name} is not the config of a gateway controller, and was left as it is") from None
        done, noted = "ok", dig(meta, "annotations", APPLIED)
        if cluster["url"] != self.url + "/api2/json":
            self.probe(ca)
            cluster["url"] = self.url + "/api2/json"
            try:
                kubectl("patch", "secret", name, "-n", ns, "--type=merge", "--patch-file=/dev/stdin", quiet=True, stdin=json.dumps({
                    "metadata": {"resourceVersion": meta["resourceVersion"], "annotations": {APPLIED: self.url}},
                    "data": {"config.yaml": base64.b64encode(json.dumps(config).encode()).decode()}}))
            except Failed as e:
                raise Failed(f"Secret {name}: {e}") from None
            done = noted = "moved"
        deployment = c["id"] + "-csi-controller"
        # Without the note on the Secret this task never changed it, so the pods started with what it holds.
        started = dig(get("deployment", deployment, "-n", ns), "spec", "template", "metadata", "annotations", APPLIED)
        if noted and started != self.url:
            kubectl("patch", "deployment", deployment, "-n", ns, "--type=merge", "-p",
                    json.dumps({"spec": {"template": {"metadata": {"annotations": {APPLIED: self.url}}}}}))
            done = "moved"
        rolled_out(deployment, ns)
        return done

    def balancer(self, c):
        """The load balancer controller has the address as an argument that Argo CD renders from the cluster's Application."""
        ns, old = c["ns"], c["lb"]["gatewayURL"]
        if old != self.url:
            self.probe(base64.b64decode(dig(get("secret", c["lb"]["secretName"], "-n", ns), "data", "ca.crt") or "").decode())
            path = "/spec/source/helm/valuesObject/loadBalancer/gatewayURL"
            kubectl("patch", "applications.argoproj.io", c["id"], "-n", c["argo"], "--type=json", "-p", json.dumps([
                {"op": "test", "path": path, "value": old}, {"op": "replace", "path": path, "value": self.url}]))
        deployment = c["id"] + "-lb-controller"

        def rendered():
            containers = dig(get("deployment", deployment, "-n", ns), "spec", "template", "spec", "containers") or []
            return any("--gateway-url=" + self.url in (x.get("args") or []) for x in containers)
        until(900, f"Argo CD has not given {deployment} the address", rendered)
        rolled_out(deployment, ns)
        return "ok" if old == self.url else "moved"

    def attach(self, c):
        """A volume is made, attached and mounted in this cluster, and deleted again: the whole way through the gateway."""
        secret = get("secret", c["csi"]["kubeconfigSecretName"], "-n", c["ns"])
        name = "gateway-check-" + secrets.token_hex(4)
        with tempfile.TemporaryDirectory() as tmp:
            path = os.path.join(tmp, "kubeconfig")
            with open(path, "wb") as f:
                f.write(base64.b64decode(secret["data"]["admin.conf"]))
            tenant = ("--kubeconfig", path)
            try:
                volume = self.mounted(name, c["csi"]["storageClasses"][0]["name"], tenant)
            finally:
                try:
                    kubectl("delete", "namespace", name, *tenant, "--ignore-not-found", "--timeout=300s", limit=330)
                except Failed as e:
                    print(f"Delete namespace {name} in cluster {c['id']} by hand: {e}", flush=True)
            until(300, f"a volume was attached, but PersistentVolume {volume} is still there",
                  lambda: not kubectl("get", "pv", volume, *tenant, "--ignore-not-found", "-o", "name").strip())
        return "ok"

    def mounted(self, name, storage_class, tenant):
        """The name of a new PersistentVolume that a running pod of the new namespace has mounted."""
        def create(*items):
            kubectl("create", *tenant, "-f", "-", stdin=json.dumps({"apiVersion": "v1", "kind": "List", "items": items}))
        meta = {"name": "check", "namespace": name}
        create({"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": name}})
        # A pod is refused until its namespace has the service account.
        until(60, f"namespace {name} has no service account", lambda: kubectl(
            "get", "serviceaccount", "default", "-n", name, *tenant, "--ignore-not-found", "-o", "name").strip())
        create({"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": meta,
                "spec": {"accessModes": ["ReadWriteOnce"], "storageClassName": storage_class,
                         "resources": {"requests": {"storage": "1Gi"}}}},
               {"apiVersion": "v1", "kind": "Pod", "metadata": meta,
                "spec": {"automountServiceAccountToken": False, "terminationGracePeriodSeconds": 1,
                         "securityContext": {"runAsNonRoot": True, "runAsUser": 65535, "seccompProfile": {"type": "RuntimeDefault"}},
                         "volumes": [{"name": "data", "persistentVolumeClaim": {"claimName": "check"}}],
                         "containers": [{"name": "check", "image": self.pause_image, "securityContext": RESTRICTED,
                                         "volumeMounts": [{"name": "data", "mountPath": "/data"}]}]}})
        until(600, f"the volume of pod {name}/check is not mounted",
              lambda: dig(get("pod", "check", "-n", name, *tenant), "status", "phase") == "Running")
        return get("pvc", "check", "-n", name, *tenant)["spec"]["volumeName"]


def rolled_out(deployment, namespace):
    kubectl("rollout", "status", "deployment/" + deployment, "-n", namespace, "--timeout=300s", limit=330)


def host(url):
    return url.removeprefix("https://").rsplit(":", 1)[0]


def clusters_of(items):
    out = []
    for app in items:
        values = dig(app, "spec", "source", "helm", "valuesObject") or {}
        # The controllers of these are not on the services cluster (chart proxmox-kamaji-cluster, pkc.kubeadm).
        if dig(app, "metadata", "deletionTimestamp") or dig(values, "controlPlane", "kind") == "kubeadm":
            continue
        csi, lb = dig(values, "proxmox", "csi") or {}, values.get("loadBalancer") or {}
        c = {"id": app["metadata"]["name"], "argo": app["metadata"]["namespace"], "ns": dig(app, "spec", "destination", "namespace"),
             "csi": {**csi["gateway"], "storageClasses": csi["storageClasses"]}
             if dig(csi, "gateway", "secretName") and csi.get("storageClasses") else None,
             "lb": lb if lb.get("secretName") else None}
        if c["csi"] or c["lb"]:
            out.append(c)
    return sorted(out, key=lambda c: c["id"])


def main():
    p = argparse.ArgumentParser()
    p.add_argument("url")
    p.add_argument("--namespace", required=True, help="the portal's, on the management cluster")
    p.add_argument("--check", default="", help="a cluster id: move it first and attach a volume in it before the others")
    p.add_argument("--probe-image", default="", help="an image with a busybox wget that knows TLS; else the portal's own")
    p.add_argument("--pause-image", required=True)
    a = p.parse_args()
    if not re.fullmatch(r"https://[0-9A-Za-z.-]+:[0-9]+", a.url):
        raise Failed(f"{a.url} is not https://<host>:<port>")
    move, failed = Move(a.url, a.probe_image, a.pause_image), []

    def say(word, what):
        print(f"{word:7}{what}", flush=True)

    def step(what, work, *args):
        try:
            say(work(*args), what)
            return True
        except (Failed, KeyError, TypeError, ValueError) as e:
            # Not the text of an unexpected error: it could quote what was read.
            say("FAILED", f"{what}: {e if isinstance(e, Failed) else 'unexpected answer (' + type(e).__name__ + ')'}")
            failed.append(what)
            return False

    def listed():
        return clusters_of(get("applications.argoproj.io", "-A", "-l", MANAGED + "=proxcloud")["items"])

    if a.check and not any(c["id"] == a.check and c["csi"] for c in listed()):
        raise Failed(f"{a.check} is not a cluster with block volumes on this services cluster. Nothing was changed")
    if not step("portal: the address of new clusters", move.portal, a.namespace):
        raise Failed("The clusters were not changed")
    clusters = listed()  # read after the portal's change: a cluster made before it is in the list
    clusters.sort(key=lambda c: c["id"] != a.check)
    for c in clusters:
        name = f"{c['ns']}/{c['id']}"
        for part, work in (("csi", move.volumes), ("lb", move.balancer)):
            if c[part]:
                step(f"{name}: {'volumes' if part == 'csi' else 'load balancers'}", work, c)
        if c["id"] == a.check:
            if not failed:
                step(f"{name}: a volume attached, mounted and deleted", move.attach, c)
            if failed:
                raise Failed("The other clusters were not changed")
    print(f"{len(clusters)} clusters at {a.url}, {len(failed)} steps failed." + (" Run this again to go on." if failed else ""))
    if not failed and not a.check and any(c["csi"] for c in clusters):
        print("No volume was attached as a test. Run it again with CHECK=<id of a cluster of yours> before you rely on the address.")
    return 1 if failed else 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Failed as e:
        print(e)
        sys.exit(1)
