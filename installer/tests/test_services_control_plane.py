#!/usr/bin/env python3
"""Offline check of the size stage 50 gives the services cluster's control plane machine: the default for a new cluster,
and what it has for one that was built with the default of an earlier release, whose template cannot change; and of the
Cluster API providers it installs on both clusters after a run that was cut off. No cluster.

Run with the installer venv: python installer/tests/test_services_control_plane.py
"""
import os
import re
import shlex
import subprocess
import tempfile
import unittest
from pathlib import Path

import yaml
from ansible.parsing.dataloader import DataLoader
from ansible.plugins.loader import init_plugin_loader
from ansible.template import Templar

PLAYBOOKS = Path(__file__).resolve().parent.parent / "playbooks"
PLAY = yaml.safe_load((PLAYBOOKS / "50-services-cluster.yml").read_text())[0]
TASKS = {t["name"]: t for t in PLAY["tasks"]}
READ, SAY, APPLY = "Read the size of the control plane machine that is there", "Say that the control plane keeps its size", "Apply the services cluster"
VERSIONS = {"kube_vip": "v0.8.9"}  # any: the machine size is what is read
DEFAULTS = yaml.safe_load((PLAYBOOKS / "group_vars/all/defaults.yml").read_text())


def find(v, key):
    """The first mapping under key, wherever the defaults nest it."""
    if isinstance(v, dict):
        return v[key] if key in v else next((r for r in (find(x, key) for x in v.values()) if r), None)
    return None


class ServicesControlPlaneTests(unittest.TestCase):
    def test_size(self):
        cp = find(DEFAULTS, "control_plane")
        default = (cp["cores"], cp["memory"])
        self.assertEqual(default, (4, 6144))
        init_plugin_loader([])  # for the lookup of the task's manifest
        loader = DataLoader()
        loader.set_basedir(str(PLAYBOOKS))
        self.assertLess(list(TASKS).index(READ), list(TASKS).index(APPLY))
        self.assertIn("{.spec.template.spec.numCores},{.spec.template.spec.memoryMiB}", TASKS[READ]["ansible.builtin.command"])
        for there, asked, want in (("", default, default), ("", (2, 8192), (2, 8192)),
                                   ("2,4096", default, (2, 4096)), ("2,6144", default, (2, 6144)),
                                   ("4,4096", default, (4, 4096)), ("4,6144", default, default),
                                   ("2,4096", (8, 8192), (8, 8192)), ("8,8192", (8, 8192), (8, 8192))):
            with self.subTest(there=there, asked=asked):
                services = dict(find(DEFAULTS, "services"), templates={"pve1": 9000}, control_plane=dict(cp, node="pve1", cores=asked[0], memory=asked[1]))
                # What the task applies: the manifest as the real template renders it with the task's own variables.
                t = Templar(loader=loader, variables={
                    **PLAY["vars"], "pc": {"services": services, "provider": {"region": "lab"}}, "pc_cp_size": {"stdout": there}, "pc_ver": VERSIONS,
                    "pc_portal_pve_url": "https://192.0.2.1:8006", "pc_services_capi_token_id": "id", "pc_services_capi_token_secret": "s",
                    "pc_ssh_public_key": "ssh-ed25519 AAAA", "svc": TASKS[APPLY]["vars"]["svc"]})
                docs = [d for d in yaml.safe_load_all(t.template(TASKS[APPLY]["vars"]["manifest"])) if d]
                machine = next(d for d in docs if d["kind"] == "ProxmoxMachineTemplate" and d["metadata"]["name"] == "pc-services-cp")
                spec = machine["spec"]["template"]["spec"]
                self.assertEqual((spec["numCores"], spec["memoryMiB"]), want)
                self.assertIs(t.template("{{ " + TASKS[SAY]["when"] + " }}"), want != asked)


class ProvidersTests(unittest.TestCase):
    PINS = {"capi": "v1.14.4", "capmox": "v0.9.2", "capi_ipam": "v1.1.0"}
    ENV = {"CAPI_VERSION": "v1.14.4", "CAPMOX_VERSION": "v0.9.2", "IPAM_VERSION": "v1.1.0", "KAMAJI_CP_VERSION": "v0.21.0", "CAAPH_VERSION": "v0.6.4"}

    def install(self, command, inventory, crd=True, **env):
        """(exit code, the arguments clusterctl got) of this command on a cluster with these lines in clusterctl's inventory."""
        with tempfile.TemporaryDirectory() as d:
            for name, body in (("kubectl", 'case "$*" in "get crd "*) [ "$CRD" != fail ] || exit 1; echo "$CRD" ;; *) printf "%s" "$HAVE" ;; esac\n'),
                               ("clusterctl", 'echo "$PROXMOX_URL$*" > "$OUT"\n')):
                Path(d, name).write_text("#!/bin/sh\n" + body)
                Path(d, name).chmod(0o755)
            r = subprocess.run(["sh", "-c", command], capture_output=True, text=True, env={
                **os.environ, **env, "PATH": d + ":" + os.environ["PATH"], "OUT": d + "/out", "HAVE": "".join(l + "\n" for l in inventory),
                "CRD": crd if isinstance(crd, str) else "crd" * crd, "BUNDLE": str(PLAYBOOKS / "files"), "PROXMOX_URL": "https://192.0.2.1:8006"})
            return r.returncode, Path(d, "out").read_text().strip() if Path(d, "out").exists() else ""

    def test_a_run_that_was_cut_off_gets_the_missing_ones(self):
        task = TASKS["Install the Cluster API providers the mgmt cluster does not have"]["ansible.builtin.script"]["cmd"]
        mgmt = "sh " + shlex.quote(str(PLAYBOOKS)) + "/" + Templar(loader=DataLoader(), variables={"pc_ver": self.PINS}).template(task)
        services = re.search(r'^sh "\$BUNDLE/capi-init\.sh" (?:.*\\\n)*.*$', (PLAYBOOKS / "files/services-platform.sh").read_text(), re.M).group()
        self.assertIn("files/capi-init.sh", [i["src"] for i in TASKS["Copy the platform bundle"]["loop"]])
        core, rest = "--core cluster-api:v1.14.4", "--infrastructure proxmox:v0.9.2 --ipam in-cluster:v1.1.0"
        for command, name, more, types in (
                (mgmt, "kubeadm", "--control-plane kubeadm:v1.14.4 " + rest, []),
                (services, "kamaji", "--control-plane kamaji:v0.21.0 " + rest + " --addon helm:v0.6.4", ["AddonProvider helm"])):
            every = ["CoreProvider cluster-api", "BootstrapProvider kubeadm", "ControlPlaneProvider " + name, "InfrastructureProvider proxmox",
                     "IPAMProvider in-cluster", *types]
            with self.subTest(name):
                whole = "init %s --bootstrap kubeadm:v1.14.4 %s" % (core, more)
                self.assertEqual(self.install(command, [], crd=False, **self.ENV), (0, whole))
                self.assertEqual(self.install(command, [], **self.ENV), (0, whole))
                self.assertEqual(self.install(command, every[:2], **self.ENV), (0, "init " + more))
                self.assertEqual(self.install(command, every, **self.ENV), (0, ""))
                code, called = self.install(command, [], crd="fail", **self.ENV)  # an API that does not answer is no empty cluster
                self.assertNotEqual(code, 0)
                self.assertEqual(called, "")

    def test_a_listed_provider_that_does_not_run_stops_the_stage(self):
        script = (PLAYBOOKS / "files/services-platform.sh").read_text()
        loop = re.search(r"^for d in capi-system/.*?^done$", script, re.M | re.S)
        self.assertGreater(loop.start(), script.index("\nup kamaji kamaji "))  # the kamaji provider needs its kinds
        names = list(TASKS)
        wait = "Wait for the Cluster API providers"
        self.assertGreater(names.index(wait), names.index("Give the proxmox provider more memory than upstream's manifest"))
        self.assertLess(names.index(wait), names.index("Apply the services cluster"))
        both = ["capi-system capi-controller-manager", "capi-kubeadm-bootstrap-system capi-kubeadm-bootstrap-controller-manager",
                "capmox-system capmox-controller-manager", "capi-ipam-in-cluster-system capi-ipam-in-cluster-controller-manager"]
        for command, more in ((TASKS[wait]["ansible.builtin.shell"], ["capi-kubeadm-control-plane-system capi-kubeadm-control-plane-controller-manager"]),
                              ("set -euo pipefail\n" + loop.group(), ["kamaji-system capi-kamaji-controller-manager", "caaph-system caaph-controller-manager"])):
            with tempfile.TemporaryDirectory() as d:
                Path(d, "kubectl").write_text('#!/bin/sh\ncase "$3 $4" in\n"rollout status") echo "$2 ${5#deploy/}" >> "$OUT"; [ "$2 ${5#deploy/}" != "$DOWN" ] ;;\n'
                                              '"get deploy") [ "$2 $5" = "$ZERO" ] || echo 1 ;;\n*) exit 2 ;;\nesac\n')
                Path(d, "k3s").write_text('#!/bin/sh\nexec "$@"\n')
                for name in ("kubectl", "k3s"):
                    Path(d, name).chmod(0o755)
                for down, zero in (("", ""), *((name, "") for name in both + more), *(("", name) for name in both + more)):
                    with self.subTest(down=down, zero=zero):  # kubectl calls a Deployment of zero replicas rolled out
                        Path(d, "out").unlink(missing_ok=True)
                        run = subprocess.run(["bash", "-c", command], capture_output=True, text=True,
                                             env={**os.environ, "PATH": d + ":" + os.environ["PATH"], "OUT": d + "/out", "DOWN": down, "ZERO": zero})
                        self.assertEqual(run.returncode == 0, not down and not zero, run.stderr)
                        if not down and not zero:
                            self.assertEqual(sorted(Path(d, "out").read_text().splitlines()), sorted(both + more))

    def test_the_proxmox_provider_is_repaired_before_anything_waits_for_it(self):
        pin = "example.org/capmox:v0.9.2@sha256:" + "0" * 64
        script = (PLAYBOOKS / "files/services-platform.sh").read_text()
        wait = re.search(r"^for d in capi-system/.*?^done$", script, re.M | re.S).group()
        services = script[script.index('sh "$BUNDLE/capi-init.sh"'):script.index("\nlog kamaji\n")] + "\n" + wait
        names = ["Run the proxmox provider at this release's image", "Give the proxmox provider more memory than upstream's manifest",
                 "Wait for the Cluster API providers"]
        self.assertEqual([n for n in TASKS if n in names], names)
        t = Templar(loader=DataLoader(), variables={"pc_ver": {"capmox_image": pin}})
        mgmt = "\n".join("sh -c " + shlex.quote(t.template(TASKS[n]["ansible.builtin.shell"])) for n in names)
        # A provider that upstream's memory limit kills: its rollout ends only at another limit.
        kubectl = """#!/bin/sh
case "$*" in
  *"set image deploy/capmox-controller-manager manager=$PIN") touch "$D/image" ;;
  *"set resources deploy/capmox-controller-manager -c manager --limits=memory=512Mi") echo 512Mi > "$D/memory" ;;
  *"set resources deploy/capi-kamaji-controller-manager "*) ;;
  *"get deploy"*limits.memory*) cat "$D/memory" ;;
  *"get deploy"*availableReplicas*) echo 1 ;;
  *"rollout status deploy/capmox-controller-manager"*) [ -e "$D/image" ] && [ "$(cat "$D/memory")" = 512Mi ] ;;
  *"rollout status"*) ;;
  "get crd "*) ;;
  *) echo "$*" >&2; exit 2 ;;
esac
"""
        for cluster, command in (("mgmt", mgmt), ("services", services)):
            with self.subTest(cluster), tempfile.TemporaryDirectory() as d:
                for name, body in (("kubectl", kubectl), ("k3s", '#!/bin/sh\nexec "$@"\n'),
                                   ("clusterctl", '#!/bin/sh\ncase "$*" in *--wait-providers*) exit 1 ;; esac\n')):
                    Path(d, name).write_text(body)
                    Path(d, name).chmod(0o755)
                Path(d, "memory").write_text("128Mi\n")
                run = subprocess.run(["bash", "-euo", "pipefail", "-c", command], capture_output=True, text=True, env={
                    **os.environ, **self.ENV, "PATH": d + ":" + os.environ["PATH"], "D": d, "PIN": pin, "CAPMOX_IMAGE": pin, "BUNDLE": str(PLAYBOOKS / "files")})
                self.assertEqual(run.returncode, 0, run.stderr)
                self.assertEqual(Path(d, "memory").read_text(), "512Mi\n")


if __name__ == "__main__":
    unittest.main()
