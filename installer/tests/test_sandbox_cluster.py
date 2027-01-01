#!/usr/bin/env python3
"""Offline check of the sandbox cluster stage 55 writes (templates/sandbox-cluster.yml.j2) and the agent-sandbox
controller it applies: where the scheduler may put the holders of Secrets. The control plane is hosted, so the system
group is the only node that runs no tenant code, and the template always renders it, with a sandbox domain or without.
Cilium's operator reads the Secrets of every namespace: it runs there and nowhere else, and must still start there
while every worker is tainted. MetalLB's controller may rewrite its own webhook's configuration and so be sent every
Secret that is written, and the agent-sandbox controller may create pods in every namespace: both run on the system
group alone too, once that group is fenced. No cluster.

Run with the installer venv: python installer/tests/test_sandbox_cluster.py
"""
import json
import re
import unittest
from pathlib import Path

import yaml
from ansible.parsing.dataloader import DataLoader
from ansible.template import Templar

PLAYBOOKS = Path(__file__).resolve().parent.parent / "playbooks"
TEMPLATE = PLAYBOOKS / "templates/sandbox-cluster.yml.j2"
SYSTEM = "node-restriction.kubernetes.io/proxcloud-system"


def values(edge):
    """The Application's values, rendered with a sandbox domain (edge) or without one."""
    machines = {"count": 1, "cores": 2, "memory": 4096, "disk": 30}
    variables = {
        "pc": {
            "sandbox": {"pool": "proxcloud-sandbox", "nodes": machines, "system_nodes": machines,
                        "network": {"vnet": "sbx", "gateway": "192.0.2.1", "subnet": "192.0.2.0/24", "nodes": "192.0.2.10-192.0.2.29",
                                    "dns": ["1.1.1.1"], "mtu": 1450, "metallb": "192.0.2.200-192.0.2.210"}},
            "services": {"templates": {"pve1": 9000}, "chart_repo": "ghcr.io/example/charts", "k8s_version": "1.35.10"},
            "provider": {"region": "lab"},
        },
        "pc_portal_pve_url": "https://192.0.2.2:8006", "pc_sandbox_token_id": "capmox@pve!pc-sandbox", "pc_sandbox_token_secret": "x",
        "pc_chart_kamaji": "0.1.20", "pc_sandbox_storage": "local", "pc_sandbox_edge_on": edge,
    }
    out = Templar(loader=DataLoader(), variables=variables).template(TEMPLATE.read_text(), convert_data=False)
    app = next(d for d in yaml.safe_load_all(out) if d and d["kind"] == "Application")
    return app["spec"]["source"]["helm"]["valuesObject"]


def agent_sandbox_placement():
    """The nodeSelector and tolerations stage 55 patches into the agent-sandbox controller, read from the shell it runs
    after the controller's apply (templated as Ansible templates it)."""
    stage = yaml.safe_load((PLAYBOOKS / "55-sandbox-cluster.yml").read_text())
    play = next(p for p in stage if p["name"] == "Build the sandbox cluster")
    task = next(t for t in play["tasks"] if t["name"] == "Apply the runtime, the guardrail and the portal's identity")
    script = Templar(loader=DataLoader(), variables={}).template(task["ansible.builtin.shell"], convert_data=False)
    applied = script.index("kubectl apply --server-side -f agent-sandbox/sandbox-with-extensions.yaml")
    m = re.search(r"kubectl -n agent-sandbox-system patch deploy agent-sandbox-controller --type merge -p '([^']*)'", script)
    if m is None or m.start() < applied:
        return None
    spec = json.loads(m.group(1))["spec"]["template"]["spec"]
    return spec.get("nodeSelector", {}), spec.get("tolerations", [])


def fits(v, group, fenced, selector=None, tolerations=None):
    """Whether a pod with selector and tolerations may be scheduled on a node of group: by default the operator, as the
    cluster chart renders it from these values."""
    selector = v.get("ciliumOperatorNodeSelector", {}) if selector is None else selector
    tolerations = v.get("ciliumOperatorTolerations", []) if tolerations is None else tolerations
    labels = dict(group.get("machineLabels", {}))  # Cluster API copies them to the Node; a kubelet cannot claim them
    taints = {t["key"] for t in group["taints"]} - ({"proxcloud.io/unsecured"} if fenced else set())
    return all(labels.get(k) == want for k, want in selector.items()) and taints <= {t["key"] for t in tolerations}


def controller_fits(v, group, fenced):
    """The same for MetalLB's controller, which has no toleration of its own."""
    metallb = v["proxmox"]["metallb"]
    return fits(v, group, fenced, metallb.get("controllerNodeSelector", {}), metallb.get("controllerTolerations", []))


class SandboxClusterTests(unittest.TestCase):
    def test_the_domain_decides_nothing_in_the_cluster(self):
        # The domain only decides whether stage 56 publishes the proxy: the cluster, its system group included, is the
        # same with it and without it.
        self.assertEqual(values(True), values(False))
        self.assertNotIn("pc_sandbox_edge_on", TEMPLATE.read_text())

    def test_operator_runs_on_the_system_group_alone(self):
        for edge in (True, False):
            v = values(edge)
            groups = {g["name"]: g for g in v["nodeGroups"]}
            self.assertEqual(set(groups), {"sandbox", "sandbox-system"}, f"edge={edge}")
            for fenced in (False, True):
                self.assertTrue(fits(v, groups["sandbox-system"], fenced), f"edge={edge}: the cluster does not come up: no node for the operator")
                self.assertFalse(fits(v, groups["sandbox"], fenced), f"edge={edge}: the operator may land beside tenant code")
            self.assertEqual(v.get("ciliumOperatorNodeSelector"), {SYSTEM: "true"}, f"edge={edge}")

    def test_metallb_controller_runs_on_the_system_group_alone(self):
        for edge in (True, False):
            v = values(edge)
            groups = {g["name"]: g for g in v["nodeGroups"]}
            for name, group in groups.items():
                self.assertFalse(controller_fits(v, group, False), f"edge={edge}: the controller may start on an unfenced {name} machine")
            self.assertTrue(controller_fits(v, groups["sandbox-system"], True), f"edge={edge}: no node for the controller")
            self.assertFalse(controller_fits(v, groups["sandbox"], True), f"edge={edge}: the controller may land beside tenant code")
            self.assertEqual(v["proxmox"]["metallb"].get("controllerNodeSelector"), {SYSTEM: "true"}, f"edge={edge}")
            self.assertEqual([t["key"] for t in v["proxmox"]["metallb"].get("controllerTolerations", [])], ["proxcloud.io/sandbox-system"])

    def test_agent_sandbox_controller_runs_on_the_system_group_alone(self):
        placement = agent_sandbox_placement()
        self.assertIsNotNone(placement, "stage 55 does not place the agent-sandbox controller after applying it")
        selector, tolerations = placement
        for edge in (True, False):
            v = values(edge)
            groups = {g["name"]: g for g in v["nodeGroups"]}
            # Where the sandbox chart puts it on the platform's separate cluster: MetalLB's controller's placement.
            self.assertEqual(selector, v["proxmox"]["metallb"]["controllerNodeSelector"])
            self.assertEqual(tolerations, v["proxmox"]["metallb"]["controllerTolerations"])
            for name, group in groups.items():
                self.assertFalse(fits(v, group, False, selector, tolerations), f"the controller may start on an unfenced {name} machine")
            self.assertTrue(fits(v, groups["sandbox-system"], True, selector, tolerations), "no node for the controller: no sandbox starts")
            self.assertFalse(fits(v, groups["sandbox"], True, selector, tolerations), "the controller may land beside tenant code")

    def test_edge_waits_for_the_sandbox_network(self):
        loader = DataLoader()
        plays = loader.load_from_file(str(PLAYBOOKS / "56-sandbox-edge.yml"))
        site = loader.load_from_file(str(PLAYBOOKS / "site.yml"))
        self.assertEqual([p["import_playbook"] for p in site][-3:],
                         ["55-sandbox-registry.yml", "56-sandbox-edge.yml", "60-register.yml"])
        for skipped in (True, None):  # Stage 55 set the fact, or found the zone and did not set it.
            variables = {"pc_sandbox_edge_on": True, "pc": {"sandbox": {
                "entry": {"public": {"bridge": "vmbr0"}}, "powerdns": {"api_url": "https://dns.example.org"}}},
                "hostvars": {"localhost": {"pc_sbx_skip": True} if skipped else {}}}
            templar = Templar(loader=loader, variables=variables)
            for play in plays:
                with self.subTest(skipped=skipped, play=play["name"]):
                    stop = next(t for t in play["tasks"] if t.get("ansible.builtin.meta") == "end_play")
                    self.assertEqual(templar.template("{{ %s }}" % stop["when"]), bool(skipped))

    def test_stage_counts_both_groups(self):
        # Both groups take addresses from sandbox.network.nodes, and the IPv6 check counts every Node: on a site that had
        # no system group its machines join during this stage, so the stage checks the range for both and waits for both.
        stage = yaml.safe_load((PLAYBOOKS / "55-sandbox-cluster.yml").read_text())
        tasks = {t["name"]: t for p in stage for t in p.get("tasks", [])}
        templar = Templar(loader=DataLoader(), variables={"pc": {"sandbox": {"nodes": {"count": 3}, "system_nodes": {"count": 2}}}})
        m = re.search(r"pc_sandbox_net_problem\(pc\.network\.cidr_pool, avoid, (.+)\) }}$", tasks["Check the sandbox network settings"]["vars"]["problem"])
        self.assertIsNotNone(m, "the network check is not given the machine count")
        self.assertEqual(str(templar.template("{{ " + m.group(1) + " }}", convert_data=False)), "5", "the network check counts one group only")
        worker_count = tasks["Apply the runtime, the guardrail and the portal's identity"]["environment"]["WORKER_COUNT"]
        self.assertEqual(str(templar.template(worker_count, convert_data=False)), "5", "stage 55 waits for one group only")


if __name__ == "__main__":
    unittest.main()
