#!/usr/bin/env python3
"""make gateway-move against a kubectl that keeps the objects of both clusters in a file. No cluster is contacted."""
import base64
import copy
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

import yaml

INSTALLER = Path(__file__).resolve().parents[1]
PLAYBOOKS = INSTALLER / "playbooks"
FIRST, VIP = "https://192.0.2.31:8443", "https://192.0.2.41:8443"
CA = "-----BEGIN CERTIFICATE-----\nTHE-AUTHORITY\n-----END CERTIFICATE-----\n"
TOKEN = "NOT-IN-ANY-OUTPUT"

# kubectl is the services cluster, or with --kubeconfig a tenant's, and `k3s kubectl` the management cluster.
KUBECTL = r'''#!%s
import json, os, sys
from pathlib import Path

here, args, side = Path(__file__).resolve().parent, sys.argv[1:], "services"
if Path(sys.argv[0]).name == "k3s":
    assert args.pop(0) == "kubectl" and "KUBECONFIG" not in os.environ
    side = "management"
elif "--kubeconfig" in args:
    i = args.index("--kubeconfig")
    assert Path(args[i + 1]).read_text() == "TENANT-KUBECONFIG"
    del args[i:i + 2]
    side = "tenant"
else:
    assert os.environ["KUBECONFIG"] == "/root/services.kubeconfig"
file = here / "state.json"
state = json.loads(file.read_text())
objects = state[side]


def flag(*names):
    for i, arg in enumerate(args):
        for name in names:
            if arg == name:
                return args[i + 1]
            if arg.startswith(name + "="):
                return arg.split("=", 1)[1]


def done(out="", code=0):
    file.write_text(json.dumps(state))
    print(out, end="")
    sys.exit(code)


verb = args[0]
if verb != "get":
    state["calls"].append(" ".join([side, *(a for a in args[:3] if not a.startswith("-") and a != "/dev/stdin")]))
for i, (when, left) in enumerate(state["fail"]):
    if " ".join([side, *args]).startswith(when):
        state["fail"][i][1] -= 1
        if left <= 0:
            continue
        print("simulated failure", file=sys.stderr)
        done(code=1)
if verb in ("get", "patch", "delete"):
    kind = args[1].split(".")[0].rstrip("s")
    name = args[2] if len(args) > 2 and not args[2].startswith("-") else ""
    key = "/".join([kind, flag("-n") or "", name])
if verb == "get":
    if not name:
        done(json.dumps({"items": [o for k, o in objects.items() if k.startswith(kind + "/")]}))
    if key not in objects:
        done(code=0 if "--ignore-not-found" in args else 1)
    out = flag("-o")
    done(objects[key]["data"]["ca.crt"] if out == r"jsonpath={.data.ca\.crt}" else name if out == "name" else json.dumps(objects[key]))
if verb == "patch":
    obj, patch = objects[key], json.loads(sys.stdin.read() if flag("--patch-file") else flag("-p"))

    def merge(into, new):
        for k, v in new.items():
            into[k] = merge(into.get(k) or {}, v) if isinstance(v, dict) else v
        return into

    if flag("--type") == "merge":
        seen = patch.get("metadata", {}).pop("resourceVersion", None)
        if seen is not None and seen != obj["metadata"]["resourceVersion"]:
            done(code=1)
        merge(obj, patch)
    else:
        for op in patch:
            *path, last = op["path"].split("/")[1:]
            at = obj
            for part in path:
                at = at[part]
            if op["op"] == "test" and at[last] != op["value"]:
                done(code=1)
            at[last] = op["value"]
        # Argo CD
        values = obj["spec"]["source"]["helm"]["valuesObject"]
        if side == "management":
            objects["deployment/portal/proxcloud-api"]["spec"]["template"]["spec"]["containers"][0]["env"][0]["value"] = values["api"]["csiGateway"]["url"]
        else:
            objects["deployment/pc-p1/%%s-lb-controller" %% name]["spec"]["template"]["spec"]["containers"][0]["args"] = ["--gateway-url=" + values["loadBalancer"]["gatewayURL"]]
    done()
if verb == "create":
    obj = json.loads(sys.stdin.read())
    for o in obj.get("items", [obj]):
        kind = {"PersistentVolumeClaim": "pvc"}.get(o["kind"], o["kind"].lower())
        if kind == "pod" and side == "services":
            state["probes"].append({e["name"]: e["value"] for e in o["spec"]["containers"][0]["env"]})
            o["status"] = {"phase": "Succeeded" if state["answers"] else "Failed"}
        elif kind == "pod":
            o["status"] = {"phase": state["volume"]}
        elif kind == "pvc":
            o["spec"]["volumeName"] = "pv-1"
        elif kind == "namespace":
            objects["serviceaccount/%%s/default" %% o["metadata"]["name"]] = {}
        objects["/".join([kind, o["metadata"].get("namespace", ""), o["metadata"]["name"]])] = o
    done()
if verb == "delete":
    for k in list(objects):
        if k == key or kind == "namespace" and k.split("/")[1] == name:
            del objects[k]
    done()
done("the probe's output" if verb == "logs" else "")
''' % sys.executable


def b64(text):
    return base64.b64encode(text.encode()).decode()


def config(url):
    return json.dumps({"features": {"provider": "capmox", "controllerVmID": 9999}, "clusters": [{
        "url": url + "/api2/json", "ca_file": "/etc/proxmox/ca.crt", "token_id": "csi@proxcloud!x", "token_secret": TOKEN, "region": "r1"}]})


def cluster(id, csi=None, lb=None, **values):
    """The Application, Secrets and Deployments of one cluster. csi: the text of config.yaml, lb: the controller's address."""
    labels, ns = {"app.kubernetes.io/managed-by": "proxcloud"}, "pc-p1"
    deployment = {"metadata": {}, "spec": {"template": {"metadata": {"labels": {}}, "spec": {"containers": [{"args": []}]}}}}
    out = {}
    if csi:
        values["proxmox"] = {"csi": {"storageClasses": [{"name": "std", "storage": "zfs"}], "gateway": {
            "secretName": id + "-csi-gateway", "kubeconfigSecretName": id + "-admin-kubeconfig"}}}
        out[f"secret/{ns}/{id}-csi-gateway"] = {"metadata": {"labels": labels, "resourceVersion": "7"},
                                                "data": {"config.yaml": b64(csi), "ca.crt": b64(CA)}}
        out[f"secret/{ns}/{id}-admin-kubeconfig"] = {"metadata": {}, "data": {"admin.conf": b64("TENANT-KUBECONFIG")}}
        out[f"deployment/{ns}/{id}-csi-controller"] = copy.deepcopy(deployment)
    if lb:
        values["loadBalancer"] = {"secretName": id + "-lb-gateway", "image": "api:v1", "gatewayURL": lb, "default": True}
        out[f"secret/{ns}/{id}-lb-gateway"] = {"metadata": {"labels": labels}, "data": {"token": b64(TOKEN), "ca.crt": b64(CA)}}
        out[f"deployment/{ns}/{id}-lb-controller"] = copy.deepcopy(deployment)
        out[f"deployment/{ns}/{id}-lb-controller"]["spec"]["template"]["spec"]["containers"][0]["args"] = ["--gateway-url=" + lb]
    out[f"application/argocd/{id}"] = {"metadata": {"name": id, "namespace": "argocd", "labels": labels}, "spec": {
        "source": {"targetRevision": "0.3.4", "helm": {"valuesObject": values}}, "destination": {"namespace": ns}}}
    return out


class GatewayMove(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)
        (self.dir / "kubectl").write_text(KUBECTL)
        (self.dir / "kubectl").chmod(0o755)
        (self.dir / "k3s").symlink_to("kubectl")
        self.state = {"calls": [], "fail": [], "probes": [], "answers": True, "volume": "Running", "tenant": {"pv//other": {}}, "management": {
            "secret/portal/proxcloud-csi-gateway-tls": {"data": {"ca.crt": b64(CA)}},
            "deployment/portal/proxcloud-api": {"spec": {"template": {"spec": {"containers": [{"name": "api", "env": [
                {"name": "PROXCLOUD_CSI_GATEWAY_URL", "value": VIP}, {"name": "PROXCLOUD_LB_CONTROLLER_IMAGE", "value": "api:v1"},
                {"name": "KEY", "valueFrom": {}}]}]}}}},
            "application/argocd/proxcloud": {"metadata": {}, "spec": {"source": {"helm": {"valuesObject": {"api": {"replicas": 3, "csiGateway": {
                "enabled": True, "url": VIP, "extraHosts": ["192.0.2.31"], "allowedCIDRs": ["192.0.2.80/32"]}}}}}}}},
            "services": {**cluster("pc-c-old", config(FIRST), FIRST), **cluster("pc-c-new", config(VIP), VIP)}}

    def run_move(self, url=VIP, *options):
        (self.dir / "state.json").write_text(json.dumps({**self.state, "calls": [], "probes": []}))
        p = subprocess.run([sys.executable, "-", url, "--namespace=portal", "--pause-image=pause", *options],
                           input=(PLAYBOOKS / "tasks/gateway-move.py").read_text(), capture_output=True, text=True, timeout=60,
                           env={"PATH": f"{self.dir}:/usr/bin:/bin", "KUBECONFIG": "/root/services.kubeconfig", "GATEWAY_MOVE_SECOND": "0"})
        self.state = json.loads((self.dir / "state.json").read_text())
        out = p.stdout + p.stderr
        for private in (TOKEN, b64(TOKEN), "TENANT-KUBECONFIG", b64(config(FIRST)), b64(config(VIP))):
            self.assertNotIn(private, out)
        return p.returncode, out

    def config(self, id):
        return base64.b64decode(self.state["services"][f"secret/pc-p1/{id}-csi-gateway"]["data"]["config.yaml"]).decode()

    def patched(self):
        return [c for c in self.state["calls"] if " patch " in c]

    def test_there_again_and_back(self):
        self.state["services"].update(cluster("pc-c-bad", '{"clusters":[{"url":"https://x","token_secret":"%s"}]}' % TOKEN))
        before = copy.deepcopy(self.state)
        code, out = self.run_move()
        self.assertEqual(code, 1, out)
        self.assertRegex(out, r"FAILED pc-p1/pc-c-bad: volumes: Secret pc-c-bad-csi-gateway is not the config")
        self.assertIn("3 clusters at " + VIP + ", 1 steps failed. Run this again", out)
        self.assertEqual(self.patched(), ["services patch secret pc-c-old-csi-gateway", "services patch deployment pc-c-old-csi-controller",
                                          "services patch applications.argoproj.io pc-c-old"])
        # One probe, from the services cluster: both Secrets of the cluster name the same authority.
        self.assertEqual(self.state["probes"], [{"CA": CA.strip(), "URL": VIP}])
        self.assertEqual(json.loads(self.config("pc-c-old")), json.loads(config(VIP)))
        # Nothing else of the cluster changed, and nothing at all of the others, of the portal and of the tenants.
        after = copy.deepcopy(self.state)
        note = {"proxcloud.io/gateway-url": VIP}
        self.assertEqual(after["services"]["secret/pc-p1/pc-c-old-csi-gateway"]["metadata"].pop("annotations"), note)
        self.assertEqual(after["services"]["deployment/pc-p1/pc-c-old-csi-controller"]["spec"]["template"]["metadata"].pop("annotations"), note)
        want = {**before["services"], **cluster("pc-c-old", json.dumps(json.loads(config(VIP))), VIP)}
        self.assertEqual(after["services"], want)
        self.assertEqual((after["management"], after["tenant"]), (before["management"], before["tenant"]))

        code, out = self.run_move()
        self.assertEqual((code, self.patched(), self.state["probes"]), (1, [], []), out)

        for key in [k for k in self.state["services"] if "pc-c-bad" in k]:
            del self.state["services"][key]
        code, out = self.run_move(FIRST)
        self.assertEqual(code, 0, out)
        # New clusters get the first address before the old ones move, and the certificate keeps both.
        self.assertEqual(self.patched()[0], "management patch applications.argoproj.io proxcloud")
        self.assertEqual(self.state["management"]["application/argocd/proxcloud"]["spec"]["source"]["helm"]["valuesObject"]["api"], {
            "replicas": 3, "csiGateway": {"enabled": True, "url": FIRST, "extraHosts": ["192.0.2.41"], "allowedCIDRs": ["192.0.2.80/32"]}})
        for id in ("pc-c-old", "pc-c-new"):
            self.assertEqual(json.loads(self.config(id)), json.loads(config(FIRST)))
            self.assertEqual(self.state["services"][f"deployment/pc-p1/{id}-lb-controller"]["spec"]["template"]["spec"]["containers"][0]["args"],
                             ["--gateway-url=" + FIRST])
        code, out = self.run_move(FIRST)
        self.assertEqual((code, self.patched(), self.state["probes"]), (0, [], []), out)

    def test_a_run_that_was_cut_short_goes_on(self):
        # The Secret is patched and the controller is not restarted: the address alone does not say that all is done.
        self.state["fail"] = [["services patch deployment pc-c-old", 1]]
        code, out = self.run_move()
        self.assertEqual(code, 1, out)
        code, out = self.run_move()
        self.assertEqual((code, self.patched()), (0, ["services patch deployment pc-c-old-csi-controller"]), out)
        # A controller that does not come up is a failure in every run, not only in the one that restarted it.
        self.state["fail"] = [["services rollout status deployment/pc-c-old-csi-controller", 2]]
        for want in (1, 1, 0):
            code, out = self.run_move()
            self.assertEqual((code, self.patched()), (want, []), out)

    def test_one_failed_cluster_does_not_stop_the_others(self):
        self.state["services"].update(cluster("pc-c-z", config(FIRST)))
        self.state["services"].update(cluster("pc-c-lb", lb=FIRST))
        self.state["services"].update(cluster("pc-c-vm", config(FIRST), FIRST, controlPlane={"kind": "kubeadm"}))
        self.state["services"]["application/argocd/pc-d-1"] = {"metadata": {"name": "pc-d-1", "namespace": "argocd"}, "spec": {}}
        self.state["fail"] = [["services patch secret pc-c-old", 1]]
        code, out = self.run_move()
        self.assertEqual(code, 1, out)
        self.assertEqual(self.config("pc-c-old"), config(FIRST))
        self.assertEqual(json.loads(self.config("pc-c-z")), json.loads(config(VIP)))
        self.assertEqual(self.config("pc-c-vm"), config(FIRST))
        self.assertIn("moved  pc-p1/pc-c-lb: load balancers", out)
        self.assertIn("4 clusters", out)

    def test_an_address_the_clusters_cannot_use_changes_nothing(self):
        before = copy.deepcopy(self.state)
        self.state["answers"] = False
        for url in (VIP, FIRST):
            code, out = self.run_move(url)
            self.assertEqual((code, self.patched(), len(self.state["probes"])), (1, [], 1), out)
            self.assertIn("does not answer the services cluster with a certificate it trusts: the probe's output", out)
            self.assertEqual([self.state[k] for k in ("services", "management")], [before[k] for k in ("services", "management")])

    def test_the_volume_check_comes_before_the_other_clusters(self):
        self.state["services"].update(cluster("pc-c-z", config(FIRST)))
        self.state["volume"] = "Pending"
        code, out = self.run_move(VIP, "--check=pc-c-z")
        self.assertEqual(code, 1, out)
        self.assertIn("The other clusters were not changed", out)
        self.assertEqual(self.config("pc-c-old"), config(FIRST))
        self.assertEqual(self.state["tenant"], {"pv//other": {}})  # nothing is left in the cluster
        self.state["volume"] = "Running"
        code, out = self.run_move(VIP, "--check=pc-c-z")
        self.assertEqual(code, 0, out)
        self.assertIn("ok     pc-p1/pc-c-z: a volume attached, mounted and deleted", out)
        self.assertNotIn("No volume was attached", out)
        self.assertEqual(json.loads(self.config("pc-c-old")), json.loads(config(VIP)))
        self.assertEqual(self.state["tenant"], {"pv//other": {}})
        code, out = self.run_move(VIP, "--check=pc-c-none")
        self.assertEqual((code, self.state["calls"]), (1, []), out)

    def test_the_playbook(self):
        stage = (PLAYBOOKS / "48-gateway-address.yml").read_text()
        play, = yaml.safe_load(stage)
        self.assertRegex((INSTALLER / "Makefile").read_text(), r"(?m)^gateway-move: .*playbooks/mgmt-hosts\.yml playbooks/mgmt-probe\.yml "
                         r"playbooks/48-gateway-address\.yml -e pc_gateway_to=\$\(TO\) -e pc_gateway_check=\$\(CHECK\)")
        self.assertLess(0, stage.find("include_tasks: tasks/services-kubeconfig.yml"))
        self.assertLess(stage.find("include_tasks: tasks/services-kubeconfig.yml"), stage.find("KUBECONFIG: /root/services.kubeconfig"))
        (self.dir / "tasks").symlink_to(PLAYBOOKS / "tasks")
        play.update({"hosts": "localhost", "connection": "local", "become": False,
                     "environment": {"PATH": f"{self.dir}:/usr/bin:/bin", "GATEWAY_MOVE_SECOND": "0"},
                     "tasks": [t for t in play["tasks"] if "include_tasks" not in str(t)]})
        (self.dir / "play.yml").write_text(yaml.safe_dump([play], sort_keys=False).replace("poll: 10", "poll: 1"))

        def run(to, ha="on", mode="split", *options):
            (self.dir / "state.json").write_text(json.dumps({**self.state, "calls": []}))
            pc = {"mode": mode, "namespace": "portal", "mgmt": {"ha": ha, "gateway_vip": "192.0.2.41"}}
            values = {"pc": pc, "pc_first_mgmt_ip": "192.0.2.31", "pc_ver": {"pause_image": "pause"}, "ansible_async_dir": str(self.dir / "async")}
            p = subprocess.run([str(Path(sys.executable).with_name("ansible-playbook")), "-i", "localhost,", "-e", json.dumps(values),
                                "-e", "pc_gateway_to=" + to, "-e", "pc_gateway_check=", *options, str(self.dir / "play.yml")],
                               cwd=INSTALLER, capture_output=True, text=True, timeout=120,
                               env={**os.environ, "ANSIBLE_CONFIG": str(INSTALLER / "ansible.cfg")})
            self.state = json.loads((self.dir / "state.json").read_text())
            self.assertNotIn(TOKEN, p.stdout + p.stderr)
            return p.returncode, " ".join((p.stdout + p.stderr).split())
        for to, ha, mode in (("", "on", "split"), ("vip", "database", "split"), ("vip", "off", "split"), ("first", "on", "allinone")):
            code, out = run(to, ha, mode)
            self.assertEqual((code, self.state["calls"]), (2, []), out)
        code, out = run("vip", "on", "split", "--check")
        self.assertEqual((code, self.state["calls"]), (0, []), out)
        code, out = run("vip")
        self.assertEqual(code, 0, out)
        self.assertIn("moved pc-p1/pc-c-old: volumes", out)
        self.assertRegex(out, r"changed=1\b")
        code, out = run("vip")
        self.assertEqual(code, 0, out)
        self.assertRegex(out, r"changed=0\b")
        self.state["services"]["secret/pc-p1/pc-c-new-csi-gateway"]["data"] = {}
        code, out = run("first", "database")
        self.assertEqual(code, 2, out)
        self.assertIn("FAILED pc-p1/pc-c-new: volumes", out)
        self.assertIn("moved pc-p1/pc-c-old: volumes", out)
        self.assertIn("Do not remove the old one", out)


if __name__ == "__main__":
    unittest.main()
