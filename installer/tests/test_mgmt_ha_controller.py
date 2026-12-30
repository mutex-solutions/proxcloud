#!/usr/bin/env python3
"""Offline management kube-vip render, ownership, and publication-order tests."""
import copy
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

import yaml
from ansible.parsing.dataloader import DataLoader
from ansible.template import Templar

INSTALLER = Path(__file__).resolve().parents[1]
PLAYBOOKS = INSTALLER / "playbooks"
IMAGE = "ghcr.io/kube-vip/kube-vip:v1.3.3@sha256:6ffacb684a7931640c402e41c027e3a45ec687df648eb3ade28943893248312f"
NAME = "proxcloud-mgmt-ha-vip"
LB_CLASS = "kube-vip.io/kube-vip-class"
OWNER = {"app.kubernetes.io/managed-by": "proxcloud-installer"}
NS = "custom-management"

K3S = r'''
import json
import sys
from pathlib import Path

directory = Path(__file__).parent
fixture = json.loads((directory / "fixture.json").read_text())
args = [arg for arg in sys.argv[1:] if not arg.startswith(("--request-timeout=", "--namespace="))]
if not args or args.pop(0) != "kubectl":
    sys.exit("unexpected k3s command")
verb, key = args[:2]
key = key.split(",")[0].split(".")[0]
with (directory / "calls").open("a") as calls:
    calls.write(f"{verb} {key}\n")
if verb in ("diff", "apply"):
    if "--server-side" not in args or "--force-conflicts" in args or "-f" not in args:
        sys.exit(3)
    (directory / verb).write_text(sys.stdin.read())
    sys.exit(fixture["diff_rc"] if verb == "diff" else 0)
if verb == "rollout":
    if "--timeout=180s" not in args:
        sys.exit(3)
    sys.exit(fixture["rollout_rc"])
if verb != "get" or key == fixture.get("unreadable"):
    sys.exit("simulated kubectl error")
if key == "nodes" and "node-role.kubernetes.io/control-plane=true,node-role.kubernetes.io/etcd=true" not in args:
    sys.exit("kubectl did not select control-plane etcd nodes")
if key == "daemonset":
    print(json.dumps(fixture["status"]))
else:
    print(json.dumps({"items": fixture[key]}))
'''


def manifest_text():
    path = PLAYBOOKS / "templates/mgmt-ha-controller.yml.j2"
    return Templar(loader=DataLoader(), variables={"pc_ver": {"mgmt_kube_vip_image": IMAGE}}).template(path.read_text())


def service(name, namespace, *, managed=True, lb_class=LB_CLASS):
    return {"kind": "Service", "metadata": {"name": name, "namespace": namespace, "labels": OWNER if managed else {}},
            "spec": {"type": "LoadBalancer", "loadBalancerClass": lb_class, "externalTrafficPolicy": "Local"}}


def make_fixture():
    return dict(
        nodes=[{"metadata": {"name": f"control-{i}"}} for i in range(3)],
        services=[], daemonsets=[], serviceaccounts=[], clusterroles=[], clusterrolebindings=[],
        diff_rc=1, rollout_rc=0,
        status={"metadata": {"generation": 2}, "status": {"observedGeneration": 2, "desiredNumberScheduled": 3,
                "updatedNumberScheduled": 3, "currentNumberScheduled": 3, "numberAvailable": 3, "numberMisscheduled": 0}},
    )


class ManagementHAController(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.manifest = manifest_text()
        cls.resources = {resource["kind"]: resource for resource in yaml.safe_load_all(cls.manifest)}

    def setUp(self):
        self.fixture = make_fixture()
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.tmp = Path(tmp.name)
        (self.tmp / "templates").symlink_to(PLAYBOOKS / "templates", target_is_directory=True)
        mock = self.tmp / "k3s"
        mock.write_text(f"#!{sys.executable}\n{K3S}")
        mock.chmod(0o755)
        (self.tmp / "test.yml").write_text(yaml.safe_dump([{
            "hosts": "localhost", "connection": "local", "gather_facts": False,
            "tasks": [
                {"ansible.builtin.include_tasks": str(PLAYBOOKS / "tasks/mgmt-ha-controller.yml")},
                {"ansible.builtin.debug": {"msg": "SERVICES_CAN_BE_PUBLISHED"}, "when": "not ansible_check_mode"},
            ],
        }]))

    def execute(self, *, ha="on", image=IMAGE, check=False):
        for name in ("calls", "diff", "apply"):
            (self.tmp / name).unlink(missing_ok=True)
        (self.tmp / "fixture.json").write_text(json.dumps(self.fixture))
        vars_file = self.tmp / "vars.json"
        vars_file.write_text(json.dumps({"pc": {"mgmt": {"ha": ha}}, "pc_ver": {"mgmt_kube_vip_image": image}, "ns": NS}))
        result = subprocess.run(
            [str(Path(sys.executable).with_name("ansible-playbook")), "-i", "localhost,", "-e", "@" + str(vars_file),
             *(["--check"] if check else []), str(self.tmp / "test.yml")],
            cwd=INSTALLER, env=dict(os.environ, PATH=str(self.tmp) + ":" + os.environ["PATH"],
                                    ANSIBLE_CONFIG=str(INSTALLER / "ansible.cfg")),
            capture_output=True, text=True, timeout=30,
        )
        calls = self.tmp / "calls"
        return result, (calls.read_text().splitlines() if calls.exists() else [])

    def publication_refused(self, message):
        result, calls = self.execute()
        output = " ".join((result.stdout + result.stderr).split())
        self.assertEqual(result.returncode, 2, output)
        self.assertIn(message, output)
        self.assertNotIn("SERVICES_CAN_BE_PUBLISHED", output)
        return calls

    def guard_refuses(self, message):
        self.assertFalse(any(call.startswith(("diff ", "apply ", "rollout ")) for call in self.publication_refused(message)))

    def test_render_matches_measured_service_only_profile(self):
        self.assertEqual(set(self.resources), {"ServiceAccount", "ClusterRole", "ClusterRoleBinding", "DaemonSet"})
        for resource in self.resources.values():
            self.assertEqual(resource["metadata"]["labels"], OWNER)
        daemonset = self.resources["DaemonSet"]["spec"]
        self.assertEqual(daemonset["updateStrategy"]["rollingUpdate"], {"maxUnavailable": 1, "maxSurge": 0})
        pod = daemonset["template"]["spec"]
        self.assertEqual(pod["nodeSelector"], {"node-role.kubernetes.io/control-plane": "true", "node-role.kubernetes.io/etcd": "true"})
        self.assertTrue(pod["hostNetwork"])
        self.assertEqual(pod["serviceAccountName"], NAME)
        container, = pod["containers"]
        self.assertEqual(container["image"], IMAGE)
        self.assertEqual(container["securityContext"], {"allowPrivilegeEscalation": False,
                         "capabilities": {"drop": ["ALL"], "add": ["NET_ADMIN", "NET_RAW"]}})
        self.assertEqual({env["name"]: env["value"] for env in container["env"] if "value" in env}, {
            "vip_interface": "", "vip_arp": "true", "vip_arpRate": "500", "cp_enable": "false",
            "svc_enable": "true", "svc_election": "true", "lb_class_only": "true", "lb_class_name": LB_CLASS,
            "vip_leaseduration": "5", "vip_renewdeadline": "3", "vip_retryperiod": "1",
            "KUBERNETES_SERVICE_HOST": "127.0.0.1", "KUBERNETES_SERVICE_PORT": "6443",
        })
        rules = self.resources["ClusterRole"]["rules"]
        self.assertTrue(any(rule["resources"] == ["endpointslices"] for rule in rules))
        self.assertFalse(any("*" in [*rule["resources"], *rule["verbs"]] or "secrets" in rule["resources"] for rule in rules))

    def test_fresh_controller_is_ready_before_services_and_check_mode_is_read_only(self):
        result, calls = self.execute(ha=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("SERVICES_CAN_BE_PUBLISHED", result.stdout)
        self.assertEqual(calls[-4:], ["diff --server-side", "apply --server-side", "rollout status", "get daemonset"])
        self.assertEqual(list(yaml.safe_load_all((self.tmp / "apply").read_text())), list(self.resources.values()))
        result, calls = self.execute(check=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertTrue(calls and all(call.startswith("get ") for call in calls))
        result, calls = self.execute(ha="database", image="unused", check=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(calls, [])

    def test_owned_controller_and_services_are_idempotent(self):
        items = copy.deepcopy(self.resources)
        controller = items["DaemonSet"]
        controller["metadata"]["uid"] = "managed-uid"
        pod = copy.deepcopy(controller["spec"]["template"])
        pod.update(kind="Pod")
        pod["metadata"].update(name=NAME + "-pod", namespace="kube-system", ownerReferences=[{
            "apiVersion": "apps/v1", "kind": "DaemonSet", "name": NAME, "uid": "managed-uid", "controller": True}])
        env = controller["spec"]["template"]["spec"]["containers"][0]["env"]
        field = env[0]["valueFrom"]["fieldRef"]
        field["apiVersion"] = "v1"  # Kubernetes fills in storage defaults.
        env[1].pop("value")  # Kubernetes omits the empty vip_interface string.
        self.fixture.update(daemonsets=[controller, pod], serviceaccounts=[items["ServiceAccount"]],
                            clusterroles=[items["ClusterRole"]], clusterrolebindings=[items["ClusterRoleBinding"]], diff_rc=0,
                            services=[service("proxcloud-ha-ingress", "kube-system"), service("proxcloud-ha-csi-gateway", NS),
                                      service("other-lb", "other", lb_class="other.io/class")])
        result, calls = self.execute()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertNotIn("apply --server-side", calls)
        self.assertIn("rollout status", calls)
        pod["metadata"]["ownerReferences"][0]["uid"] = "other-uid"
        self.guard_refuses("existing kube-vip workload Pod")

    def test_foreign_services_fail_before_controller_is_written(self):
        self.fixture["services"] = [service("same-class", "another-namespace")]
        self.guard_refuses("is already used by Service another-namespace/same-class")
        self.fixture["services"] = [service("proxcloud-ha-csi-gateway", NS, managed=False)]
        self.guard_refuses("will not adopt or reconfigure Service")
        self.fixture["services"] = [service("proxcloud-ha-ingress", "kube-system", lb_class="another.io/class")]
        self.guard_refuses("will not adopt or reconfigure Service")

    def test_foreign_workloads_and_drift_fail_closed(self):
        controller = copy.deepcopy(self.resources["DaemonSet"])
        controller["metadata"]["namespace"] = "another-namespace"
        self.fixture["daemonsets"] = [controller]
        self.guard_refuses("existing kube-vip workload DaemonSet")
        controller["metadata"]["namespace"] = "kube-system"
        controller["metadata"]["labels"] = {}
        self.guard_refuses("will not adopt or reconfigure DaemonSet")
        controller["metadata"]["labels"] = OWNER
        controller["spec"]["template"]["spec"]["containers"][0]["env"].append({"name": "vip_address", "value": "192.0.2.40"})
        self.guard_refuses("expected the installer-owned G0 controller")
        self.fixture["daemonsets"] = []
        role = copy.deepcopy(self.resources["ClusterRole"])
        role["rules"].append({"apiGroups": ["*"], "resources": ["*"], "verbs": ["*"]})
        self.fixture["clusterroles"] = [role]
        self.guard_refuses("its ownership or permissions do not match")

    def test_gate_errors_and_incomplete_readiness_stop_publication(self):
        result, calls = self.execute(image=IMAGE.split("@")[0])
        self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
        self.assertIn("requires the digest-pinned kube-vip image", result.stdout)
        self.assertEqual(calls, [])
        self.fixture["unreadable"] = "services"
        self.guard_refuses("cannot inspect services")
        self.fixture.pop("unreadable")
        missing = self.fixture["nodes"].pop()
        self.guard_refuses("exactly three non-deleting")
        self.fixture["nodes"].append(missing)
        self.fixture["diff_rc"] = 2
        calls = self.publication_refused("Check whether the management VIP controller needs an update")
        self.assertNotIn("apply --server-side", calls)
        self.fixture.update(diff_rc=0, rollout_rc=1)
        self.publication_refused("Wait for the management VIP controller")
        self.fixture["rollout_rc"] = 0
        self.fixture["status"]["status"]["numberAvailable"] = 2
        self.publication_refused("not current and available on all three control-plane nodes")


if __name__ == "__main__":
    unittest.main()
