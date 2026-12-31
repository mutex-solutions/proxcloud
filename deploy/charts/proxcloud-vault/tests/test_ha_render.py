"""Offline W2 profile; these assertions do not exercise OpenBao or the scheduler."""

import json
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

from test_render import CHART, EXAMPLE, helm, render, yaml


HA = yaml.safe_load((CHART / "examples/values-three-voters.yaml").read_text())
BASE = "bao-" + EXAMPLE["installationID"]
SERVICE = BASE + "-ha"


def objects(docs, kind):
    return {name: o for (k, name), o in docs.items() if k == kind}


class ThreeVoters(unittest.TestCase):
    def test_closed_stages(self):
        for changes in ({"replicas": 2}, {"replicas": 4}, {"replicas": 3}, {"haStage": "complete"},
                        HA | {"haStage": "auto"}, HA | {"bootstrap": True}, HA | {"adopt": True},
                        HA | {"replicas": "3"}, HA | {"haStage": "join-one", "bootstrap": True}):
            with self.subTest(changes=changes):
                self.assertNotEqual(helm(EXAMPLE | changes).returncode, 0)
        disabled = helm(EXAMPLE | HA | {"enabled": False})
        self.assertEqual((disabled.returncode, disabled.stdout.strip()), (0, ""))
        self.assertNotEqual(helm(EXAMPLE | HA, namespace="default").returncode, 0)
        self.assertEqual(helm(EXAMPLE | HA, lint=True).returncode, 0)
        upgrade = subprocess.run(["helm", "template", "vault", str(CHART), "-n", "vault", "--is-upgrade", "-f", "-"],
                                 input=yaml.safe_dump(EXAMPLE | HA), capture_output=True, text=True)
        self.assertNotEqual(upgrade.returncode, 0)
        self.assertIn("refuses Helm upgrades", upgrade.stderr)

    def test_staged_voter_identities(self):
        previous = {}
        for stage, count in (("seed", 1), ("join-one", 2), ("complete", 3)):
            docs = render(**(HA | {"haStage": stage}))
            sets = objects(docs, "StatefulSet")
            self.assertEqual(len(sets), count)
            # With fewer than three pods it would refuse every eviction.
            self.assertEqual(len(objects(docs, "PodDisruptionBudget")), int(stage == "complete"))
            # Moving forward cannot roll, resize or replace a running member.
            self.assertEqual({n: sets[n] for n in previous}, previous)
            previous = sets
            for i in range(count):
                name = BASE if i == 0 else f"{BASE}-peer-{i}"
                s = sets[name]["spec"]
                self.assertEqual((s["serviceName"], s["ordinals"]["start"], s["replicas"]), (SERVICE, i, 1))
                self.assertEqual(s["updateStrategy"], {"type": "OnDelete"})
                self.assertEqual(set(s["persistentVolumeClaimRetentionPolicy"].values()), {"Retain"})
                self.assertEqual(s["volumeClaimTemplates"][0]["spec"]["accessModes"], ["ReadWriteOnce"])
                self.assertEqual(s["volumeClaimTemplates"][0]["metadata"]["name"], f"raft-{BASE}-ha")
                node = f"{name}-{i}"
                host = f"{node}.{SERVICE}.vault.svc"
                pod = s["template"]["spec"]
                container, = pod["containers"]
                self.assertFalse(pod["automountServiceAccountToken"])
                self.assertEqual(container["readinessProbe"]["httpGet"]["path"], "/v1/sys/health?standbyok=true")
                vols = {v["name"]: v for v in pod["volumes"]}
                self.assertNotIn("bootstrap", vols)
                self.assertEqual(vols["tls"]["secret"]["secretName"], f"{name}-ha-tls")
                self.assertEqual(vols["seal"]["secret"]["secretName"], SERVICE + "-seal-" + EXAMPLE["sealID"])
                conf = json.loads(docs["ConfigMap", vols["config"]["configMap"]["name"]]["data"]["server.json"])
                self.assertEqual((conf["api_addr"], conf["cluster_addr"]), (f"https://{host}:8200", f"https://{host}:8201"))
                raft = conf["storage"]["raft"]
                self.assertEqual(raft["node_id"], node)
                if i == 0:
                    self.assertNotIn("retry_join", raft)
                else:
                    peers = [f'{BASE if j == 0 else f"{BASE}-peer-{j}"}-{j}.{SERVICE}.vault.svc' for j in range(3) if j != i]
                    self.assertEqual(raft["retry_join"], [dict(leader_api_addr=f"https://{h}:8200", leader_tls_servername=h,
                                                              leader_ca_cert_file="/tls/ca.crt") for h in peers])
        for s in objects(render(**(HA | {"dataSlot": 2})), "StatefulSet").values():
            self.assertEqual(s["spec"]["volumeClaimTemplates"][0]["metadata"]["name"], f"raft-{BASE}-ha-r2")
            self.assertIn({"name": f"raft-{BASE}-ha-r2", "mountPath": "/data"}, s["spec"]["template"]["spec"]["containers"][0]["volumeMounts"])
        single = render()["StatefulSet", BASE]["spec"]
        seed = previous[BASE]["spec"]
        # K8s rejects patching these immutable fields; there is no PVC-name overlap either.
        self.assertNotEqual(single["selector"], seed["selector"])
        self.assertNotEqual(single["serviceName"], seed["serviceName"])
        self.assertNotEqual(single["volumeClaimTemplates"][0]["metadata"]["name"], seed["volumeClaimTemplates"][0]["metadata"]["name"])
        first = render(**(HA | {"haStage": "seed", "bootstrap": True}))
        only, = objects(first, "StatefulSet").values()
        self.assertIn("-config=/bootstrap/initialize.json", only["spec"]["template"]["spec"]["containers"][0]["command"])

    def test_config_change_replaces_voters(self):
        # The server reads its file at the start only, so a new file needs a new pod.
        with tempfile.TemporaryDirectory() as tmp:
            chart = Path(shutil.copytree(CHART, Path(tmp) / "chart"))
            template = chart / "templates/_topology.tpl"
            text = template.read_text()
            self.assertEqual(text.count('"disable_mlock": true,'), 1)
            template.write_text(text.replace('"disable_mlock": true,', '"disable_mlock": true, "log_level": "debug",'))
            for values in (EXAMPLE, EXAMPLE | HA):
                old = objects(render(**values), "StatefulSet")
                new = objects(render(chart=chart, **values), "StatefulSet")
                self.assertEqual(old.keys(), new.keys())
                for name in old:
                    self.assertNotEqual(old[name]["spec"]["template"], new[name]["spec"]["template"])

    def test_quorum_and_network(self):
        docs = render(**HA)
        self.assertEqual(set(objects(docs, "Service")), {SERVICE, SERVICE + "-edge"})
        self.assertEqual(docs["Service", SERVICE]["spec"]["clusterIP"], "None")
        lb = docs["Service", SERVICE + "-edge"]["spec"]
        self.assertFalse(lb["allocateLoadBalancerNodePorts"])
        self.assertEqual(lb["loadBalancerSourceRanges"], EXAMPLE["portalSources"])
        self.assertEqual([p["port"] for p in lb["ports"]], [9445])
        self.assertFalse(objects(docs, "Secret") or objects(docs, "Ingress"))
        quorum, = objects(docs, "PodDisruptionBudget").values()
        q = quorum["spec"]["selector"]
        self.assertEqual(quorum["spec"]["minAvailable"], 2)
        edge = docs["Deployment", SERVICE + "-edge"]["spec"]
        self.assertEqual(edge["replicas"], 2)
        for spec, labels in [(s["spec"], q) for s in objects(docs, "StatefulSet").values()] + [(edge, edge["selector"])]:
            pod = spec["template"]
            self.assertEqual(pod["spec"]["nodeSelector"], {"node-restriction.kubernetes.io/proxcloud-node-group": "system"})
            self.assertTrue(labels["matchLabels"].items() <= pod["metadata"]["labels"].items())
            self.assertEqual(pod["spec"]["affinity"]["podAntiAffinity"], {"requiredDuringSchedulingIgnoredDuringExecution": [
                {"labelSelector": labels, "topologyKey": key} for key in ("kubernetes.io/hostname", "topology.kubernetes.io/zone")]})
        policy = docs["CiliumNetworkPolicy", SERVICE]["spec"]
        ports = [{"ports": [{"port": p, "protocol": "TCP"} for p in ("8200", "8201")]}]
        self.assertEqual(policy["endpointSelector"], q)
        self.assertEqual(policy["ingress"], [{"fromEndpoints": [edge["selector"]], "toPorts": [{"ports": [{"port": "8200", "protocol": "TCP"}]}]},
                                             {"fromEndpoints": [q], "toPorts": ports}])
        self.assertEqual(policy["egress"][0], {"toEndpoints": [q], "toPorts": ports})
        self.assertEqual(len(policy["egress"]), 2)
        cfg = docs["ConfigMap", SERVICE + "-edge"]["data"]["haproxy.cfg"]
        self.assertIn("http-check expect status 200", cfg)
        self.assertNotIn("standbyok", cfg)
        for name, s in objects(docs, "StatefulSet").items():
            host = f'{name}-{s["spec"]["ordinals"]["start"]}.{SERVICE}.vault.svc'
            self.assertIn(f"verify required verifyhost {host} sni str({host}) check check-sni {host}", cfg)


if __name__ == "__main__":
    unittest.main()
