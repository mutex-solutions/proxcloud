#!/usr/bin/env python3
"""Offline stage-60 payload tests. No PVE/API requests, inventory secrets or generated site files.

Run with the existing installer venv: python installer/tests/test_registration.py
"""
import copy
import json
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest.mock import patch

import yaml
from ansible.errors import AnsibleError
from ansible.parsing.dataloader import DataLoader
from ansible.plugins.loader import filter_loader, init_plugin_loader
from ansible.template import Templar

HERE = Path(__file__).resolve().parent
INSTALLER = HERE.parent
sys.path.insert(0, str(INSTALLER / "filter_plugins"))
import proxcloud as f  # noqa: E402

init_plugin_loader()
filter_loader.add_directory(str(INSTALLER / "filter_plugins"))
DEFAULTS = yaml.safe_load((INSTALLER / "playbooks/group_vars/all/defaults.yml").read_text())["pc_defaults"]
STAGE = yaml.safe_load((INSTALLER / "playbooks/60-register.yml").read_text())
PLAY = next(play for play in STAGE if play.get("name") == "Register with the portal")
TASKS = {task["name"]: task for task in PLAY["tasks"]}
CA = (HERE / "fixtures/pve-ca.pem").read_text()  # public, disposable self-signed fixture; private key discarded
PIN = ":".join(["AB"] * 32)
URL = "https://pve1.example.test:8006"
URLS = ["https://pve2.example.test:8006", "https://pve3.example.test:8006/api2/json"]


class ConnectionTests(unittest.TestCase):
    def test_legacy_leaf_fingerprint(self):
        self.assertEqual(f.pve_connection({}, URL, fingerprint=PIN), {"apiUrl": URL, "fingerprint": PIN})
        self.assertEqual(f.pve_connection({"fingerprint": PIN.lower()}, URL, fingerprint="wrong")["fingerprint"], PIN.lower())

    def test_ha_urls_and_explicit_ca(self):
        site = {"portal_api_urls": URLS, "cluster_ca": CA}
        with patch("socket.create_connection", side_effect=AssertionError("no endpoint probe")):
            out = f.pve_connection(site, URL)
        self.assertEqual(out, {"apiUrl": URL, "apiUrls": URLS, "caCert": CA, "insecureTls": False})
        self.assertNotIn("clusterCA", out)  # ignored spelling must never be emitted
        self.assertEqual(f.pve_connection(site, URL, out), out)
        out["apiUrls"].append("https://not-in-input.test")
        self.assertEqual(site["portal_api_urls"], URLS)

    def test_omitted_and_null_preserve_installed_trust(self):
        for trust in ({}, {"insecureTls": False}, {"insecureTls": True}, {"fingerprint": PIN},
                      {"fingerprint": ""}, {"caCert": CA, "fingerprint": PIN, "insecureTls": False}):
            stored = {"apiUrl": URL, "apiUrls": URLS, **trust, "tokenId": "rotated@pve!keep"}
            before = copy.deepcopy(stored)
            for site in ({}, {"portal_api_urls": None, "cluster_ca": None}):
                out = f.pve_connection(site, URL, stored, "not-used")
                self.assertEqual(out, {"apiUrl": URL, "apiUrls": URLS, **trust})
            self.assertEqual(stored, before)

    def test_explicit_empty_list_clears_only_failover(self):
        stored = {"apiUrls": URLS, "caCert": CA, "fingerprint": PIN, "insecureTls": False}
        self.assertEqual(f.pve_connection({"portal_api_urls": []}, URL, stored),
                         {"apiUrl": URL, **stored, "apiUrls": []})

    def test_explicit_ca_disables_old_insecure_bypass(self):
        out = f.pve_connection({"cluster_ca": CA}, URL, {"insecureTls": True, "fingerprint": PIN})
        self.assertIs(out["insecureTls"], False)
        self.assertEqual(out["fingerprint"], PIN)
        self.assertEqual(out["caCert"], CA)

    def test_fresh_missing_trust_never_becomes_insecure(self):
        for site in ({}, {"portal_api_urls": URLS}, {"cluster_ca": None}):
            with self.assertRaisesRegex(ValueError, "no pinned PVE fingerprint"):
                f.pve_connection(site, URL)
        with self.assertRaisesRegex(ValueError, "SHA-256"):
            f.pve_connection({}, URL, fingerprint="invalid")

    def test_explicit_invalid_ca_never_falls_back_to_pin(self):
        for bad in ("", " ", "missing-file.pem", "-----BEGIN CERTIFICATE-----\nbad\n-----END CERTIFICATE-----",
                    CA + "\n-----BEGIN PRIVATE KEY-----\nDO-NOT-RENDER\n-----END PRIVATE KEY-----", CA * 100, False, 1):
            with self.assertRaises(ValueError) as failure:
                f.pve_connection({"cluster_ca": bad}, URL, {"caCert": CA, "fingerprint": PIN}, PIN)
            self.assertNotIn("DO-NOT-RENDER", str(failure.exception))
            self.assertNotIn(CA, str(failure.exception))

    def test_urls_validated_without_echoing_credentials(self):
        for bad in ("not-a-list", False, [None], ["https://u:DO-NOT-RENDER@pve.test"],
                    ["https://pve.test?token=DO-NOT-RENDER"], ["https://pve.test#DO-NOT-RENDER"],
                    ["https://pve.test?"], ["https://pve.test#"],
                    ["ftp://pve.test"], ["https://pve.test:bad"], ["https://pve.test:0"],
                    ["https://pve.test/wrong/path"], ["https://pve.test/ with-space"]):
            with self.assertRaises(ValueError) as failure:
                f.pve_connection({"portal_api_urls": bad}, URL, fingerprint=PIN)
            self.assertNotIn("DO-NOT-RENDER", str(failure.exception))
        self.assertEqual(f.pve_connection({"portal_api_urls": ["http://pve.test:8006"]}, URL, fingerprint=PIN)["apiUrls"],
                         ["http://pve.test:8006"])  # no global TLS-policy migration in this bounded fix


class GatewayMACPlayTests(unittest.TestCase):
    def test_stage_60_applies_on_healthy_nodes_and_warns_about_unverified_ones(self):
        imports = [play for play in STAGE if play.get("import_playbook") == "gateway-arp.yml"]
        self.assertEqual(len(imports), 1, "stage 60 has no shared, best-effort gateway announcement play")
        self.assertLess(STAGE.index(imports[0]), STAGE.index(PLAY))
        zone_read = next(task for task in STAGE[0]["tasks"] if task.get("register") == "pc_zones")
        self.assertIs(zone_read.get("ignore_errors"), True, "a failed zone read must not stop stage 60")
        self.assertGatewayPlay(imports[0])

    def test_add_node_applies_the_same_workaround_even_on_retry(self):
        stage = yaml.safe_load((INSTALLER / "playbooks/70-add-node.yml").read_text())
        imports = [play for play in stage if play.get("import_playbook") == "gateway-arp.yml"]
        self.assertEqual(len(imports), 1, "add-node does not apply the gateway announcement workaround")
        self.assertNotIn("when", imports[0], "a retry must run the workaround even if it skips the join")
        self.assertGatewayPlay(imports[0], adding=True)

    def assertGatewayPlay(self, entry, adding=False):
        path = "/etc/sysctl.d/90-proxcloud-arp-notify.conf"
        key = "net.ipv4.conf.all.arp_notify"
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            stub = root / "node-command"
            stub.write_text('''#!/bin/sh
case "$1" in
  -s) printf '%s\\n' "$NODE_NAME";;
  -u) printf '%s\\n' "$NODE_UID";;
  -n) cat "$NODE_DIR/running";;
  -p) [ "$(cat "$2")" = 'net.ipv4.conf.all.arp_notify = 1' ] || exit 1
      if [ "$NODE_NAME" != stuck ] || [ "$REFUSE_STUCK" != yes ]; then echo 1 > "$NODE_DIR/running"; fi
      cat "$2";;
  *) exit 1;;
esac
''')
            stub.chmod(0o755)
            for command in ("hostname", "id", "sysctl"):
                (root / command).symlink_to(stub)
            # SSH already logged in as root; a Proxmox node need not have sudo installed.
            ssh = root / "ssh"
            ssh.write_text('#!/bin/sh\nfor command do :; done\nexec /bin/sh -c "$command"\n')
            ssh.chmod(0o755)
            sudo = root / "sudo"
            escalated = root / "sudo-attempted"
            sudo.write_text(f'#!/bin/sh\ntouch "{escalated}"\nexit 127\n')
            sudo.chmod(0o755)
            hosts = {"offline": {"ansible_host": "127.0.0.1", "ansible_port": 1,
                                 "ansible_connection": "ssh", "ansible_ssh_timeout": 1}}
            for alias, name in (("inventory-alias", "healthy"), ("stuck", "stuck"), ("removed", "removed")):
                node = root / alias
                node.mkdir()
                (node / "running").write_text("0\n")
                hosts[alias] = {"ansible_connection": "local", "ansible_python_interpreter": sys.executable,
                                "ansible_become": False, "test_node_name": name}
            del hosts["inventory-alias"]["ansible_become"]
            hosts["inventory-alias"].update(ansible_connection="ssh", ansible_ssh_executable=str(ssh),
                                            ansible_ssh_transfer_method="piped", ansible_become_exe=str(sudo))
            sudo_used = root / "sudo-used"
            if adding:
                # The joining node logs in without root privileges but has passwordless sudo.
                sudo_allowed = root / "sudo-allowed"
                sudo_allowed.write_text(f'#!/bin/sh\ntouch "{sudo_used}"\nexec "{ssh}" "$@"\n')
                sudo_allowed.chmod(0o755)
                del hosts["stuck"]["ansible_become"]
                hosts["stuck"].update(ansible_connection="ssh", ansible_ssh_executable=str(ssh),
                                      ansible_ssh_transfer_method="piped", ansible_become_exe=str(sudo_allowed),
                                      test_node_uid="1000")
            inventory = root / "hosts.yml"
            inventory.write_text(yaml.safe_dump({"all": {"hosts": {"localhost": {"ansible_connection": "local"}},
                                                        "children": {"pve": {"hosts": hosts}}}}))
            content = (INSTALLER / "playbooks" / entry["import_playbook"]).read_text()
            plays = yaml.safe_load(content.replace(path, str(root / "{{ inventory_hostname }}" / Path(path).name)))
            # Only the play targeting Proxmox hosts needs a stub or elevated privileges.
            plays[0].update(environment={"PATH": f"{root}:/usr/bin:/bin",
                            "NODE_NAME": "{{ test_node_name | default(inventory_hostname) }}",
                            "NODE_UID": "{{ test_node_uid | default('0') }}",
                            "REFUSE_STUCK": "no" if adding else "yes",
                            "NODE_DIR": str(root / "{{ inventory_hostname }}")})
            writes = next(task["block"] for task in plays[0]["tasks"][0]["block"] if "block" in task)
            persist = next(task["ansible.builtin.copy"] for task in writes if "ansible.builtin.copy" in task)
            del persist["owner"], persist["group"]
            (root / entry["import_playbook"]).write_text(yaml.safe_dump(plays))
            playbook = root / "test.yml"
            rows = [{"type": "node", "name": name} for name in ("healthy", "offline", "missing", "stuck")]
            zone = {"zone": "old-zone", "type": "simple"}
            initial = {"pc_status": {"json": {"data": rows}}, "pc_zones": {"json": {"data": [zone]}},
                       "pc_c": {"results": [{}, {}, {"json": {"data": [zone]}}]}}
            playbook.write_text(yaml.safe_dump([
                {"hosts": "localhost", "gather_facts": False, "tasks": [{"set_fact": initial}]},
                entry,
                {"hosts": "localhost", "gather_facts": False, "tasks": [{"debug": {"msg": "Registration continues"}}]},
            ]))
            cli = [Path(sys.executable).with_name("ansible-playbook"), "-i", inventory, playbook, "-e",
                   json.dumps({"pc": {"network": {"default_zone": "overlay", "kind": "evpn"}}, "pc_node": "stuck"})]
            if not adding:
                limited = subprocess.run([*cli, "--limit", "localhost"], capture_output=True, text=True, timeout=30)
                self.assertEqual(limited.returncode, 0, limited.stdout + limited.stderr)
                self.assertIn("WARNING: gateway MAC announcements were not verified on healthy", limited.stdout)
                fallback = subprocess.run([*cli, "--limit", "localhost", "-e", '{"pc_zones": {}}'],
                                          capture_output=True, text=True, timeout=30)
                self.assertEqual(fallback.returncode, 0, fallback.stdout + fallback.stderr)
                self.assertIn("WARNING: gateway MAC announcements were not verified on healthy", fallback.stdout)
                for kind in ("simple", "evpn"):
                    with self.subTest(kind=kind, zones=[]):
                        empty_site = subprocess.run([*cli, "--limit", "localhost", "-e", json.dumps({
                            "pc_zones": {"json": {"data": []}}, "pc": {"network": {"kind": kind}},
                        })], capture_output=True, text=True, timeout=30)
                        self.assertEqual(empty_site.returncode, 0, empty_site.stdout + empty_site.stderr)
                        warning = "WARNING: gateway MAC announcements were not verified on healthy"
                        if kind == "simple":
                            self.assertIn(warning, empty_site.stdout)
                        else:
                            self.assertNotIn("WARNING: gateway MAC announcements were not verified", empty_site.stdout)
            result = subprocess.run(cli, capture_output=True, text=True, timeout=30)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertIn("Registration continues", result.stdout)
            self.assertFalse(escalated.exists(), "Ansible attempted sudo on an SSH connection already running as root")
            if adding:
                self.assertTrue(sudo_used.exists(), "Ansible did not use sudo for the non-root SSH login")
            self.assertEqual((root / "stuck" / "running").read_text(), "1\n" if adding else "0\n")
            self.assertEqual((root / "stuck" / Path(path).name).read_text(), f"{key} = 1\n")
            self.assertFalse((root / "removed" / Path(path).name).exists())
            if adding:
                self.assertNotIn("WARNING: gateway MAC announcements were not verified", result.stdout)
                self.assertEqual((root / "inventory-alias" / "running").read_text(), "0\n")
            else:
                self.assertIn(f"sysctl -n {key}", result.stdout)
                for name in ("offline", "missing", "stuck"):
                    self.assertIn(f"WARNING: gateway MAC announcements were not verified on {name}", result.stdout)
                self.assertNotIn("WARNING: gateway MAC announcements were not verified on healthy", result.stdout)
                self.assertEqual((root / "inventory-alias" / Path(path).name).read_text(), f"{key} = 1\n")
                self.assertEqual((root / "inventory-alias" / "running").read_text(), "1\n")


class NodesWithGPUsTests(unittest.TestCase):
    """The steps of stage 60 that say on the Kubernetes provider whether nodes can have GPUs, with a kubectl that shows a Deployment
    and a portal that takes one request."""
    STEPS = ["Read the Cluster API provider for Proxmox that runs", "Read the providers with the Kubernetes one", "Find the Kubernetes provider whose nodes can have GPUs",
             "Say on the Kubernetes provider that its nodes can have GPUs", "Report that nodes with GPUs stay off"]
    CREATED = next(item for item in TASKS["Register the managed-service providers"]["loop"] if item["config"]["provider"] == "kamaji")
    SAID = [("/api/v1/admin/service/k8s-1/gpu-node-groups", {"proxmoxServiceId": "pve-1"})]

    @staticmethod
    def row(cluster=None, id="k8s-1", compute="pve-1", **more):
        return {"id": id, "name": "Fixture Kubernetes", "type": "CLOUD",
                "config": {"provider": "kamaji", "cluster": {"proxmoxServiceId": compute, "versions": {}, **(cluster or {})}, **more}}

    @staticmethod
    def deployment(image, generation=3, **status):
        return json.dumps({"metadata": {"generation": generation}, "spec": {"replicas": 1, "template": {"spec": {"containers": [
            {"name": "proxy", "image": "example.org/proxy:v1"}, {"name": "manager", "image": image}]}}},
            "status": {"observedGeneration": 3, "replicas": 1, "updatedReplicas": 1, "availableReplicas": 1, **status}})

    @staticmethod
    def image(build):
        return "ghcr.io/mutex-solutions/proxcloud-capmox:v0.9.2-pc.%s@sha256:%s" % (build, "a" * 64)

    def run_steps(self, deployment, rows, answer=200):
        rows = [{"id": "pve-1", "name": "Fixture", "type": "CLOUD", "config": {"provider": "proxmox"}}, *rows]
        puts = []

        class Portal(BaseHTTPRequestHandler):
            def do(self):
                body = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or "null")
                status, data = 200, {"data": rows}
                if self.command == "PUT":
                    puts.append((self.path, body))
                    status, data = answer, {"errors": {"message": "This provider has its nodes on another Proxmox provider"}}
                raw = json.dumps(data).encode()
                self.send_response(status)
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)
            do_GET = do_PUT = do
            log_message = lambda *a: None  # noqa: E731

        srv = ThreadingHTTPServer(("127.0.0.1", 0), Portal)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "kubectl").write_text('#!/bin/sh\n[ "$KUBECONFIG" = /root/services.kubeconfig ] && [ -n "$DEPLOYMENT" ] || exit 1\nprintf %s "$DEPLOYMENT"\n')
            (root / "kubectl").chmod(0o755)
            play = {"hosts": "localhost", "connection": "local", "gather_facts": False, "environment": {"PATH": f"{root}:/usr/bin:/bin", "DEPLOYMENT": deployment},
                    "vars": {"pc": {"mode": "split", "provider": {"name": "Fixture"}}, "api_key": {"id": "pk", "secretKey": "NOT-IN-ANY-ANSWER"},
                             "pc_service": {"id": "pve-1"}, "pc_svc_api": "http://127.0.0.1:%d/api/v1" % srv.server_port},
                    "tasks": [TASKS[name] for name in self.STEPS]}
            (root / "play.yml").write_text(yaml.safe_dump([play]))
            result = subprocess.run([str(Path(sys.executable).with_name("ansible-playbook")), "-i", "localhost,", str(root / "play.yml")],
                                    cwd=INSTALLER, capture_output=True, text=True, timeout=60,
                                    env={"ANSIBLE_CONFIG": str(INSTALLER / "ansible.cfg"), "PATH": "/usr/bin:/bin", "HOME": directory})
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        return puts, " ".join(result.stdout.split())

    def filtered(self, deployment, *rows):
        return f.gpu_node_groups(list(rows), deployment, "Fixture Kubernetes", "pve-1")

    def test_a_new_and_an_upgraded_site_get_the_key(self):
        """Nothing of the row goes back with it: what the operator saves meanwhile stays (the portal's tests)."""
        self.assertNotIn("gpuNodeGroups", self.CREATED["config"]["cluster"])  # a create does not know what runs
        self.assertIn("proxmoxServiceId", self.CREATED["config"]["cluster"])  # and says whose nodes these are
        puts, out = self.run_steps(self.deployment(self.image("5")), [self.row({"rootVolumeGiB": 80, "workerFirewall": True})])
        self.assertEqual(puts, self.SAID)
        self.assertNotIn("stay off on Fixture", out)
        self.assertEqual(self.filtered(self.deployment(self.image("12")), self.row()), {"id": "k8s-1"})

    def test_a_site_whose_provider_ignores_gpus_gets_none(self):
        for image in (self.image("2"), self.image("4"), "registry.k8s.io/capmox/cluster-api-provider-proxmox:v0.9.2",
                      "ghcr.io/mutex-solutions/proxcloud-capmox:v0.9.2-pc.5@pending"):
            self.assertEqual(self.filtered(self.deployment(image), self.row()), {}, image)
        puts, out = self.run_steps(self.deployment(self.image("4")), [self.row()])
        self.assertEqual(puts, [])
        self.assertNotIn("stay off on Fixture", out)

    def test_a_rollout_that_has_not_finished_gets_none(self):
        """The Deployment names pc.5, and the pod of pc.4 is the one that works."""
        for what in ({"replicas": 2, "unavailableReplicas": 1}, {"updatedReplicas": 0}, {"availableReplicas": 0}, {"observedGeneration": 2}, {"generation": 4}):
            self.assertIn("does not run its new image alone yet", self.filtered(self.deployment(self.image("5"), **what), self.row())["why"], what)
        off = json.loads(self.deployment(self.image("5"), replicas=0, updatedReplicas=0, availableReplicas=0))
        off["spec"]["replicas"] = 0
        self.assertIn("why", self.filtered(json.dumps(off), self.row()))
        for deployment, why in ((self.deployment(self.image("5"), replicas=2, unavailableReplicas=1), "does not run its new image alone yet"),
                                ("", "could not be read")):  # "": kubectl fails
            puts, out = self.run_steps(deployment, [self.row()])
            self.assertEqual(puts, [])
            self.assertIn("Node groups with GPUs stay off on Fixture Kubernetes: the Deployment capmox-system/capmox-controller-manager " + why, out)

    def test_what_is_there_stays(self):
        for value in (False, True):
            self.assertEqual(self.filtered(self.deployment(self.image("5")), self.row({"gpuNodeGroups": value})), {})
        self.assertEqual(self.filtered(self.deployment(self.image("5")), self.row({"gpuNodeGroups": None})), {"id": "k8s-1"})

    def test_only_the_row_of_this_site_is_told(self):
        """A name says nothing: another row can have it."""
        ours, new = self.row(), self.deployment(self.image("5"))
        for other in (self.row(id="k8s-2", compute="pve-2"), self.row(id="k8s-2", platformInstallationId="pi-1"), {**self.row(id="k8s-2"), "type": "OTHER"},
                      {"id": "db", "name": "Fixture Kubernetes", "type": "CLOUD", "config": {"provider": "dbaas"}}, {"id": "none", "name": "Fixture Kubernetes", "type": "CLOUD"},
                      {"id": "bare", "name": "Fixture Kubernetes", "type": "CLOUD", "config": {"provider": "kamaji"}}):
            self.assertEqual(self.filtered(new, other, ours), {"id": "k8s-1"}, other)
            self.assertIn("0 Kubernetes providers have the name", self.filtered(new, other)["why"], other)
        puts, out = self.run_steps(new, [ours, self.row(id="k8s-2")])
        self.assertEqual(puts, [])
        self.assertIn("stay off on Fixture Kubernetes: 2 Kubernetes providers have the name Fixture Kubernetes", out)

    def test_a_refused_request_does_not_stop_the_run(self):
        puts, out = self.run_steps(self.deployment(self.image("5")), [self.row()], answer=409)
        self.assertEqual(puts, self.SAID)
        self.assertIn("Node groups with GPUs stay off on Fixture Kubernetes: the portal answered This provider has its nodes on another Proxmox provider.", out)

    def test_the_build_is_the_one_the_portal_wants(self):
        go = (INSTALLER.parent / "internal/platformlife/capmox.go").read_text()
        self.assertEqual(f.CAPMOX_GIVES_GPUS, int(re.search(r"^const capmoxGivesGPUs = (\d+)$", go, re.M)[1]))


class BackupKeyTests(unittest.TestCase):
    """The database provider of the installer's object store: stage 60 lets the portal make a key for each project, and make backup-key
    changes the old one, with a kubectl that lists Secrets and backups, a portal and a store."""
    STORE = {"mode": "vm", "endpoint": "https://s3.example.test", "internalEndpoint": "http://192.0.2.5:9000"}
    CREATED = next(item for item in TASKS["Register the managed-service providers"]["loop"] if item["config"]["provider"] == "dbaas")
    REPO = DEFAULTS["services"]["chart_repo"]
    ROTATE = yaml.safe_load((INSTALLER / "playbooks/47-backup-key.yml").read_text())[0]
    OLD, NEW = "pc-db-p1/pc-d-aaaaaaa1-backup-s3 Y25wZy1iYWNrdXBzLXN2Yw==", "pc-db-p1/pc-d-aaaaaaa1-backup-s3 Y25wZy1iYWNrdXAtcDEtZGIx"

    @staticmethod
    def row(id="db-1", endpoint="http://192.0.2.5:9000", bucket="cnpg-backups", provider="dbaas", config=None, **backup):
        return {"id": id, "name": "Renamed", "type": "CLOUD", "config": {"provider": provider, **(config or {}), "database": {
            "lbAddressPool": "services", "engines": {"postgresql": {"versions": ["17"], "default": "17"}},
            "backup": {"endpoint": endpoint, "bucket": bucket, "prefix": "backups", **backup}}}}

    def run_tasks(self, tasks, rows, secrets="", backups="", recoveries="", old_secret="old-secret", charts=""):
        """(exit code, PUTs to the portal, calls to the store, the secret file afterwards, output)"""
        puts, calls = [], []

        class Server(BaseHTTPRequestHandler):
            def do(self):
                raw = self.rfile.read(int(self.headers.get("Content-Length") or 0))
                answer = b"{}"
                if self.path.startswith("/api/v1/"):
                    if self.command == "PUT":
                        puts.append((self.path, json.loads(raw)))
                    answer = json.dumps({"data": rows}).encode()
                else:
                    calls.append((self.command, self.path, raw.decode()))
                self.send_response(200)
                self.send_header("Content-Length", str(len(answer)))
                self.end_headers()
                if self.command != "HEAD":
                    self.wfile.write(answer)
            do_GET = do_PUT = do_POST = do_HEAD = do
            log_message = lambda *a: None  # noqa: E731

        srv = ThreadingHTTPServer(("127.0.0.1", 0), Server)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)
        url = "http://127.0.0.1:%d" % srv.server_port
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "object-store.json").write_text(json.dumps({**self.STORE, "internalEndpoint": url}))
            (root / "admin-api-key.json").write_text('{"id": "pk", "secretKey": "NOT-IN-ANY-ANSWER"}')
            (root / "rustfs-cnpg-secret").write_text(old_secret + "\n")
            (root / "kubectl").write_text('#!/bin/sh\n[ "$KUBECONFIG" = /root/services.kubeconfig ] || exit 1\ncase "$*" in "-n proxcloud-registry exec deploy/pc-registry -c registry -- wget "*" http://127.0.0.1:5000/v2/charts/database-cluster/tags/list") [ -n "$CHARTS" ] || { echo "registry is down" >&2; exit 1; }; printf "%s\\n" "$CHARTS";; *" secrets "*) printf "%s\\n" "$SECRETS";; *" backups.postgresql.cnpg.io "*) printf "%s\\n" "$BACKUPS";; *" pods -l cnpg.io/jobRole=full-recovery "*) printf "%s\\n" "$RECOVERIES";; *) exit 1;; esac\n')
            (root / "kubectl").chmod(0o755)
            for row in rows:
                backup = row["config"]["database"]["backup"]
                backup.update({k: url for k in ("endpoint", "adminApiUrl") if backup.get(k) == "http://192.0.2.5:9000"})
            for script in ("files", "tasks"):
                (root / script).symlink_to(INSTALLER / "playbooks" / script)
            play = {"hosts": "localhost", "connection": "local", "gather_facts": False,
                    "environment": {"PATH": f"{root}:/usr/bin:/bin", "SECRETS": secrets, "BACKUPS": backups, "RECOVERIES": recoveries, "CHARTS": charts},
                    "vars": {**self.ROTATE["vars"], "pc": {"mode": "split", "provider": {"name": "Fixture"}, "namespace": "x", "object_store": {"mode": "vm"}, "services": {"chart_repo": self.REPO}},
                             "pc_cluster_registry": self.REPO.removesuffix("/charts"), "pc_chart_database": "0.8.0",
                             "pc_svc_api": url + "/api/v1", "pc_gen": str(root), "pc_services": {"json": {"data": rows}}, "pc_backup_key_retries": 0, "key_held_seconds": 0,
                             "pc_rustfs_access_key": "root", "pc_rustfs_secret_key": "root-secret", "pc_alnum": "chars=ascii_letters,digits length=32"},
                    "tasks": tasks}
            (root / "play.yml").write_text(yaml.safe_dump([play]))
            result = subprocess.run([str(Path(sys.executable).with_name("ansible-playbook")), "-i", "localhost,", str(root / "play.yml")],
                                    cwd=INSTALLER, capture_output=True, text=True, timeout=120,
                                    env={"ANSIBLE_CONFIG": str(INSTALLER / "ansible.cfg"), "PATH": "/usr/bin:/bin", "HOME": directory})
            secret = (root / "rustfs-cnpg-secret").read_text().strip()
        output = " ".join((result.stdout + result.stderr).split())
        for private in ("root-secret", "old-secret", "NOT-IN-ANY-ANSWER", *([secret] if secret != old_secret else [])):
            self.assertNotIn(private, output)
        return result.returncode, puts, calls, secret, output, url

    def test_a_new_site_registers_the_admin_api(self):
        backup, secret = self.CREATED["config"]["database"]["backup"], self.CREATED["secret"]
        self.assertEqual(backup["adminApiUrl"], backup["endpoint"])
        self.assertEqual({k for k in secret if k.startswith("backupAdmin")}, {"backupAdminAccessKey", "backupAdminSecretKey"})

    def test_the_rows_of_this_store(self):
        rows = [self.row(), self.row("public", endpoint="https://s3.example.test/"), self.row("elsewhere", endpoint="https://s3.other.test"),
                self.row("bucket", bucket="other"), self.row("platform", platformManaged=True), self.row("k8s", provider="kamaji"),
                {"id": "bare", "config": {"provider": "dbaas"}}, {"id": "empty"}]
        self.assertEqual([r["id"] for r in f.store_backup_providers(rows, self.STORE)], ["db-1", "public"])

    def test_an_upgraded_site_gets_the_admin_api_once(self):
        task = [TASKS["Let the portal make a backup key for each project"]]
        code, puts, _, _, output, url = self.run_tasks(task, [self.row(), self.row("other", endpoint="https://s3.other.test")])
        self.assertEqual(code, 0, output)
        self.assertEqual(puts, [("/api/v1/admin/service/db-1", {
            "config": {"database": {"lbAddressPool": "services", "engines": {"postgresql": {"versions": ["17"], "default": "17"}},
                                    "backup": {"endpoint": url, "bucket": "cnpg-backups", "prefix": "backups", "adminApiUrl": url}}},
            "secret": {"backupAdminAccessKey": "root", "backupAdminSecretKey": "root-secret"}})])
        code, puts, _, _, output, _ = self.run_tasks(task, [self.row(adminApiUrl="http://192.0.2.5:9000")])
        self.assertEqual((code, puts), (0, []), output)

    def test_an_upgraded_site_fences_its_databases_once(self):
        """Before v0.20.0 nothing kept a database of an installer's site off its private network."""
        self.assertEqual(self.CREATED["config"]["database"]["egressFence"], "public")
        names = [t["name"] for t in PLAY["tasks"]]
        task = TASKS["Keep the databases off the site's private network"]
        # The PUT replaces the whole block, so it follows a read that is newer than the other writes of it.
        self.assertGreater(names.index(task["name"]), names.index("Read the providers with the Kubernetes one"))
        self.assertGreater(names.index(task["name"]), names.index("Let the portal write the egress policy of databases"))
        row = self.pinned("0.8.0")
        code, puts, _, _, output, url = self.run_tasks([task], [row, self.row("other", endpoint="https://s3.other.test")])
        self.assertEqual(code, 0, output)
        self.assertEqual(puts, [("/api/v1/admin/service/db-1", {"config": {"database": {
            "lbAddressPool": "services", "engines": {"postgresql": {"versions": ["17"], "default": "17"}}, "egressFence": "public",
            "backup": {"endpoint": url, "bucket": "cnpg-backups", "prefix": "backups", "adminApiUrl": url}}}})])

        def fence(*rows):
            return [r["id"] for r in f.unfenced_database_providers(rows, self.STORE, self.REPO)]
        self.assertEqual(fence(self.pinned("0.8.0")), ["db-1"])
        for said in (False, True, "public"):
            row = self.pinned("0.8.0")
            row["config"]["database"]["egressFence"] = said
            self.assertEqual(fence(row), [], said)
        self.assertEqual(fence(self.pinned("0.8.0"), self.pinned("0.8.0", id="db-2")), [])
        self.assertEqual(fence(self.pinned("0.8.0", repo="registry.example.test/charts"), self.pinned("0.8.0", id="p", platformInstallationId="pi-1")), [])

    def test_the_right_to_fence_databases(self):
        role = next(yaml.safe_load_all((INSTALLER.parent / "deploy/dbaas-cluster/egress-rbac.yaml").read_text()))
        self.assertEqual(role["rules"], [{"apiGroups": ["cilium.io"], "resources": ["ciliumnetworkpolicies"], "verbs": ["get", "create", "patch"]}])
        self.assertIn("deploy/dbaas-cluster/egress-rbac.yaml", TASKS["Let the portal write the egress policy of databases"]["ansible.builtin.command"]["stdin"])
        self.assertIn("deploy/dbaas-cluster/egress-rbac.yaml", (INSTALLER / "playbooks/50-services-cluster.yml").read_text())

    CHART_STEPS = ["Read which database charts the services cluster's registry has", "Find the database provider with a chart that makes no new PostgreSQL database",
                   "Give new databases the chart of this release", "Report a database provider that makes no new PostgreSQL database"]
    CHARTS = '{"name": "charts/database-cluster", "tags": ["0.5.3", "0.8.0"]}'

    def pinned(self, version, id="db-1", repo=None, name="database-cluster", **more):
        argocd = {"namespace": "argocd", "project": "proxcloud-dbaas", "chartRepo": repo or self.REPO, "chartName": name, "chartVersion": version}
        return self.row(id, adminApiUrl="http://192.0.2.5:9000", config={"argocd": argocd, **more})

    def test_an_upgraded_site_makes_new_databases_with_the_chart_of_the_release(self):
        """Up to v0.16.1 the installer registered a chart before 0.6.0, which has PostgreSQL on Debian 11 only."""
        tasks = [TASKS[name] for name in self.CHART_STEPS]
        code, puts, _, _, output, _ = self.run_tasks(tasks, [self.pinned("0.5.3")], charts=self.CHARTS)
        self.assertEqual(code, 0, output)
        self.assertEqual(puts, [("/api/v1/admin/service/db-1", {"config": {"argocd": {
            "namespace": "argocd", "project": "proxcloud-dbaas", "chartRepo": self.REPO, "chartName": "database-cluster", "chartVersion": "0.8.0"}}})])
        self.assertNotIn("makes no new PostgreSQL database:", output)
        # make services did not run yet, so the registry lacks the chart, or it does not answer.
        for charts in ('{"name": "charts/database-cluster", "tags": ["0.5.3"]}', ""):
            code, puts, _, _, output, _ = self.run_tasks(tasks, [self.pinned("0.5.3")], charts=charts)
            self.assertEqual((code, puts), (0, []), output)
            self.assertIn("Renamed stays on database chart 0.5.3 and makes no new PostgreSQL database: chart 0.8.0 was not found", output)
            self.assertEqual("registry is down" in output, not charts, output)

    def test_only_an_old_chart_pin_of_the_installer_moves(self):
        def pins(*rows, tags=self.CHARTS):
            return f.database_chart_pins(list(rows), self.STORE, self.REPO, "0.8.0", tags)
        for version in ("0.5.3", "v0.5.1", "0.5.x"):
            self.assertEqual(pins(self.pinned(version))[0]["argocd"]["chartVersion"], "0.8.0", version)
        for row in (self.pinned("0.6.0"), self.pinned("0.7.3"), self.pinned("1.0.0"), self.pinned(""), self.pinned("0.5.3", repo="registry.example.test/charts"),
                    self.pinned("0.5.3", name="other"), self.pinned("0.5.3", platformInstallationId="pi-1"), self.row(), {"id": "empty"}):
            self.assertEqual(pins(row), [], row)
        for tags in ("", "not json", '{"tags": null}'):
            self.assertIn("make services", pins(self.pinned("0.5.3"), tags=tags)[0]["why"], tags)
        two = pins(self.pinned("0.5.3"), self.pinned("0.8.0", id="db-2"))
        self.assertEqual([(p["id"], "argocd" in p) for p in two], [("db-1", False)])
        self.assertIn("more than one database provider", two[0]["why"])

    def test_backup_key_uses_the_selected_management_server(self):
        self.assertEqual(self.ROTATE["hosts"], PLAY["hosts"])
        self.assertRegex((INSTALLER / "Makefile").read_text(),
                         r"(?m)^backup-key: .*playbooks/mgmt-hosts\.yml playbooks/mgmt-probe\.yml playbooks/47-backup-key\.yml")

    def rotate(self, rows, **found):
        skip = ("Find the API", "Note the API's address", "Get the kubeconfig of the services cluster")
        return self.run_tasks([t for t in copy.deepcopy(self.ROTATE["tasks"]) if t["name"] not in skip], rows, **found)

    def test_the_old_key_is_changed_when_nobody_holds_it(self):
        code, puts, calls, secret, output, _ = self.rotate([self.row(adminApiUrl="http://192.0.2.5:9000")], secrets=self.NEW, backups="pc-db-p1/b1 completed",
                                                      recoveries="pc-db-p1/pc-d-aaaaaaa2-1-full-recovery-x Succeeded")
        self.assertEqual(code, 0, output)
        self.assertRegex(secret, r"^[A-Za-z0-9]{32}$")
        self.assertEqual(puts, [("/api/v1/admin/service/db-1", {"secret": {"backupSecretKey": secret}})])
        self.assertEqual([json.loads(body)["secretKey"] for method, path, body in calls if path == "/rustfs/admin/v3/add-user?accessKey=cnpg-backups-svc"], [secret])

    def test_nothing_changes_while_the_old_key_is_needed(self):
        ready = [self.row(adminApiUrl="http://192.0.2.5:9000")]
        for rows, found, why in ((ready, {"secrets": self.NEW + "\n" + self.OLD}, "still hold the old key, and nothing was changed: pc-db-p1/pc-d-aaaaaaa1-backup-s3."),
                                 (ready, {"secrets": self.NEW, "backups": "pc-db-p1/b1 completed\npc-db-p1/b2 running"}, "are not over: pc-db-p1/b2."),
                                 (ready, {"secrets": self.NEW, "recoveries": "pc-db-p1/pc-d-aaaaaaa2-1-full-recovery-x Running"}, "are not over: pc-db-p1/pc-d-aaaaaaa2-1-full-recovery-x."),
                                 ([self.row()], {"secrets": self.NEW}, "Run make upgrade first")):
            code, puts, calls, secret, output, _ = self.rotate(copy.deepcopy(rows), **found)
            self.assertNotEqual(code, 0, output)
            self.assertIn(why, output)
            self.assertEqual((puts, calls, secret), ([], [], "old-secret"))


class StageRenderTests(unittest.TestCase):

    def render(self, directory, site=None, row=None, pin=PIN, rows=None):
        # Only synthetic files created here; never point this renderer at a real site's generated directory.
        root = Path(directory)
        if pin is not None:
            (root / "pve-fingerprint").write_text(pin + "\n")
        pc = copy.deepcopy(DEFAULTS)
        pc["pve"].update({"api_url": "https://installer-only.test:8006", "portal_api_url": URL, **(site or {})})
        pc["provider"].update(name="Fixture", region="test", region_name="Test")
        variables = copy.deepcopy(PLAY["vars"])
        variables.update(pc=pc, pc_gen=str(root), pc_portal_pve_url=URL, pc_sandbox_on=False, pc_sandbox_edge_on=False, pc_first_mgmt_ip="192.0.2.80",
                         pc_sandbox_registry_on=False, pc_services={"json": {"data": rows if rows is not None else ([row] if row else [])}},
                         hostvars={"localhost": {"pc_status": {"json": {"data": [{"type": "node", "ip": "192.0.2.11"}]}},
                                                 "pc_nodes": ["pve1"], "pc_profiles": {"std": {"storages": {"*": "local-zfs"}}},
                                                 "pc_default_profile": "std"}},
                         fio={}, api_key={"id": "pk-fixture", "secretKey": "ADMIN-SECRET-NOT-IN-CONFIG"},
                         pc_svc_api="http://api.fixture.invalid/api/v1")
        templar = Templar(loader=DataLoader(), variables=variables)
        variables["pc_service"] = templar.template(TASKS["Note the existing provider before rendering its configuration"]["ansible.builtin.set_fact"]["pc_service"])
        variables["pc_provider_connection"] = templar.template(TASKS["Resolve the provider endpoints and certificate trust locally"]["ansible.builtin.set_fact"]["pc_provider_connection"])
        # Updating available_variables clears Ansible's template cache after the set_fact step.
        templar.available_variables = variables
        return templar, templar.template(variables["provider"])

    def test_fresh_payload_and_create_retry_noop(self):
        with tempfile.TemporaryDirectory() as directory:
            templar, provider = self.render(directory)
            self.assertEqual(provider["config"]["apiUrl"], URL)
            self.assertEqual(provider["config"]["fingerprint"], PIN)
            self.assertNotIn("apiUrls", provider["config"])
            self.assertNotIn("caCert", provider["config"])
            self.assertNotIn("insecureTls", provider["config"])
            self.assertNotIn("secret", provider)
            row = {"id": "fixture-provider", **provider}
            templar, _ = self.render(directory, row=row, pin=None)
            self.assertFalse(templar.template("{{ " + TASKS["Keep the configuration of an existing provider in line"]["when"] + " }}"))

    def test_only_the_portal_adds_a_second_location(self):
        guard = TASKS["Refuse a second location"]
        self.assertLess(list(TASKS).index(guard["name"]), list(TASKS).index("Register the Proxmox provider"))
        self.assertIn("portal", guard["ansible.builtin.fail"]["msg"])
        other = {"id": "west", "name": "West", "config": {"provider": "proxmox"}}
        with tempfile.TemporaryDirectory() as directory:
            _, provider = self.render(directory)
            own = {"id": "east", **provider}
            for rows, refuse in [([], False), ([other], True), ([own], False), ([other, own], True)]:
                templar, _ = self.render(directory, rows=rows)
                self.assertEqual(templar.template("{{ " + guard["when"] + " }}"), refuse, rows)
            # A rerun of the first installer site must still work after the portal added a peer.
            (Path(directory) / "operator-seeded").touch()
            for rows, refuse in [([other, own], False), ([other], True)]:
                templar, _ = self.render(directory, rows=rows)
                self.assertEqual(templar.template("{{ " + guard["when"] + " }}"), refuse, rows)

    def test_single_provider_can_change_primary_and_keep_failovers(self):
        with tempfile.TemporaryDirectory() as directory:
            _, provider = self.render(directory)
            (Path(directory) / "token-platform").write_text("PLATFORM-TOKEN\n")
            row = {"id": "east", **provider}
            guard = TASKS["Refuse a second location"]
            update = TASKS["Keep the configuration of an existing provider in line"]
            for seeded, stored in [(False, []), (True, []), (True, [URLS[1]])]:
                with self.subTest(seeded=seeded, stored=stored):
                    if seeded:
                        (Path(directory) / "operator-seeded").touch()
                    row["config"].update(apiUrl=URLS[0], apiUrls=stored)
                    templar, _ = self.render(directory, row=row, pin=None)
                    self.assertFalse(templar.template("{{ " + guard["when"] + " }}"))
                    self.assertTrue(templar.template("{{ " + update["when"] + " }}"))
                    config = templar.template(update["proxcloud_api"]["body"])["config"]
                    self.assertEqual(config["apiUrl"], URL)
                    self.assertEqual(config["apiUrls"], stored)

    def test_with_a_peer_the_same_name_requires_a_shared_portal_endpoint(self):
        with tempfile.TemporaryDirectory() as directory:
            _, provider = self.render(directory)
            row = {"id": "east", **provider}
            other = {"id": "west", "name": "West", "config": {"provider": "proxmox"}}
            guard = TASKS["Refuse a second location"]
            (Path(directory) / "operator-seeded").touch()
            for primary, stored, requested, refuse in [
                (URLS[0], [], None, True),
                (URLS[0], [URLS[1]], None, True),  # inherited failovers do not identify this inventory
                (URLS[0], [URLS[1]], URLS, False),
                (URLS[0], [URL.upper() + "/api2/json/"], None, False),
                ("", [], None, True),
            ]:
                row["config"].update(apiUrl=primary, apiUrls=stored)
                templar, _ = self.render(directory, {"portal_api_urls": requested}, rows=[row, other])
                self.assertEqual(templar.template("{{ " + guard["when"] + " }}"), refuse, (primary, stored, requested))
            # Check the row from the second GET too, before any PUT to that id.
            names = list(TASKS)
            between = names[names.index("Note the provider") + 1:names.index("Keep the configuration of an existing provider in line")]
            self.assertTrue(any(TASKS[name].get("when") == guard["when"] and "ansible.builtin.fail" in TASKS[name] for name in between))

    def test_split_registers_only_owned_ranges_for_peers(self):
        with tempfile.TemporaryDirectory() as directory:
            templar, provider = self.render(directory)
            self.assertEqual(provider["config"]["installerNetwork"]["platformCidrs"], [])
            variables = templar.available_variables.copy()
            pc = variables["pc"]
            pc["mode"] = "split"
            variables["pc_sandbox_edge_on"] = True
            pc["sandbox"]["entry"]["public"].update(bridge="wan", address="198.51.100.42/24")
            pc["services"]["network"].update(prefix=23, endpoint="192.0.2.10", nodes=["192.0.2.32-192.0.2.47"], metallb="192.0.2.90-192.0.2.99")
            pc["network"]["blocked_cidrs"] = ["192.0.2.60/32"]
            templar.available_variables = variables
            expected = {"platformPrefix": "192.0.2.0/23", "platformCidrs": ["192.0.2.10/32", "192.0.2.32/28"],
                        "loadBalancers": ["192.0.2.90-192.0.2.99"], "ingress": "192.0.2.80", "sandboxIngress": "198.51.100.42"}
            self.assertEqual(templar.template(PLAY["vars"]["provider"])["config"]["installerNetwork"], expected)
            self.assertEqual(templar.template(PLAY["vars"]["provider_update"])["installerNetwork"], expected)

    def test_ha_registers_both_ingress_addresses_until_cutback(self):
        with tempfile.TemporaryDirectory() as directory:
            templar, _ = self.render(directory)
            variables = templar.available_variables.copy()
            for mode in ("off", "database", "on", True):
                with self.subTest(mode=mode):
                    variables["pc"]["mgmt"].update(ha=mode, vip="192.0.2.81", gateway_vip="192.0.2.82")
                    templar.available_variables = variables
                    create = templar.template(PLAY["vars"]["provider"])["config"]["installerNetwork"]
                    update = templar.template(PLAY["vars"]["provider_update"])["installerNetwork"]
                    self.assertEqual(create, update)
                    self.assertEqual(create["ingress"], "192.0.2.80")
                    if mode in ("on", True):
                        self.assertEqual(create["ingressAddresses"], ["192.0.2.80", "192.0.2.81"])
                    else:
                        self.assertNotIn("ingressAddresses", create)

    def test_two_locations_do_not_install_peer_rules_at_upgrade(self):
        with tempfile.TemporaryDirectory() as directory:
            _, initial = self.render(directory)
            del initial["config"]["installerNetwork"]
            # The inventory no longer blocks this local range. The peer list belongs to the portal.
            initial["config"]["network"].update(blockedCidrs=["192.0.2.128/25"], peerBlockedCidrs=["203.0.113.7/32"])
            rows = [{"id": "first", **initial}, {"id": "second", "name": "West", "type": "CLOUD", "config": {"provider": "proxmox"}}]
            templar, _ = self.render(directory, rows=rows, pin=None)
            task = TASKS["Keep the configuration of an existing provider in line"]
            changed = "{{ " + task["when"] + " }}"
            self.assertTrue(templar.template(changed))
            body = templar.template(task["proxcloud_api"]["body"])
            self.assertEqual(body["config"]["installerNetwork"]["ingress"], "192.0.2.80")
            self.assertEqual(body["config"]["network"]["blockedCidrs"], [])
            self.assertEqual(body["config"]["network"]["peerBlockedCidrs"], ["203.0.113.7/32"])
            rows[0]["config"].update(body["config"])
            templar, _ = self.render(directory, rows=rows, pin=None)
            self.assertFalse(templar.template(changed))
            for item in PLAY["tasks"]:
                api = item.get("proxcloud_api", {})
                if api.get("method") == "PUT":
                    self.assertNotIn("confirmPeerBlockedCidrs", api["body"])

    def test_a_rerun_keeps_the_switch_for_customers_own_gateways(self):
        with tempfile.TemporaryDirectory() as directory:
            _, initial = self.render(directory)
            self.assertNotIn("customerGateway", initial["config"]["network"])
            initial["config"]["network"].update(customerGateway=True, blockedCidrs=["192.0.2.128/25"])
            row = {"id": "fixture-provider", **initial}
            templar, _ = self.render(directory, row=row, pin=None)
            task = TASKS["Keep the configuration of an existing provider in line"]
            self.assertTrue(templar.template("{{ " + task["when"] + " }}"))  # blockedCidrs is the inventory's
            network = templar.template(task["proxcloud_api"]["body"])["config"]["network"]
            self.assertEqual(network["blockedCidrs"], [])
            self.assertIs(network["customerGateway"], True)
            # The switch alone is no reason to write.
            row["config"]["network"]["blockedCidrs"] = []
            templar, _ = self.render(directory, row=row, pin=None)
            self.assertFalse(templar.template("{{ " + task["when"] + " }}"))

    def test_kubernetes_provider_names_the_registered_proxmox(self):
        # Without it the portal has to guess in a project with two Proxmox providers.
        providers = {item["config"]["provider"]: item for item in TASKS["Register the managed-service providers"]["loop"]}
        with tempfile.TemporaryDirectory() as directory:
            _, initial = self.render(directory)
            templar, _ = self.render(directory, row={"id": "fixture-provider", **initial}, pin=None)
            named = providers["kamaji"]["config"]["cluster"]["proxmoxServiceId"]
            self.assertEqual(templar.template(named), "fixture-provider")

    def test_new_ca_without_generated_fingerprint_file(self):
        with tempfile.TemporaryDirectory() as directory:
            templar, provider = self.render(directory, {"portal_api_urls": URLS, "cluster_ca": CA}, pin=None)
            self.assertEqual(provider["config"]["apiUrls"], URLS)
            self.assertEqual(provider["config"]["caCert"], CA)
            self.assertIs(provider["config"]["insecureTls"], False)
            self.assertNotIn("fingerprint", provider["config"])
            self.assertNotIn("secret", provider)

    def test_existing_provider_merge_keeps_unrelated_config_secret_and_token(self):
        with tempfile.TemporaryDirectory() as directory:
            _, initial = self.render(directory)
            config = initial["config"]
            config.update(apiUrls=URLS, caCert=CA, fingerprint=PIN.lower(), insecureTls=False,
                          tokenId="rotated@pve!token", services={"compute": {"test": False}},
                          custom={"retain": [1, 2]}, capabilities={"detectedAt": "keep"}, timeoutSeconds=41)
            row = {"id": "fixture-provider", **initial, "secret": {"tokenSecret": "CIPHERTEXT-DO-NOT-RENDER"}}
            before = copy.deepcopy(row)
            templar, provider = self.render(directory, row=row, pin=None)
            task = TASKS["Keep the configuration of an existing provider in line"]
            self.assertFalse(templar.template("{{ " + task["when"] + " }}"))
            body = templar.template(task["proxcloud_api"]["body"])
            self.assertNotIn("secret", body)
            self.assertNotIn("tokenId", body["config"])
            self.assertNotIn("services", body["config"])
            self.assertNotIn("CIPHERTEXT-DO-NOT-RENDER", json.dumps(body))
            self.assertNotIn("ADMIN-SECRET-NOT-IN-CONFIG", json.dumps(body))
            self.assertEqual({**row["config"], **body["config"]}, row["config"])
            self.assertEqual(row, before)
            self.assertEqual(provider["config"]["apiUrls"], URLS)
            self.assertEqual(provider["config"]["caCert"], CA)

    def test_connection_only_update_then_second_retry_noop(self):
        with tempfile.TemporaryDirectory() as directory:
            _, initial = self.render(directory)
            initial["config"].update(insecureTls=True, custom={"retained": True})
            row = {"id": "fixture-provider", **initial}
            site = {"portal_api_urls": URLS, "cluster_ca": CA}
            templar, _ = self.render(directory, site, row=row, pin=None)
            task = TASKS["Keep the configuration of an existing provider in line"]
            self.assertTrue(templar.template("{{ " + task["when"] + " }}"))
            # The portal sends the token to a new address only when it comes along. It is tried there first.
            (Path(directory) / "token-platform").write_text("PLATFORM-TOKEN\n")
            probe = TASKS["Test the platform token at each new address of the provider"]
            # One test per new address, with that address alone: the stored one answers and must not stand in for it.
            self.assertEqual(templar.template(probe["loop"]), URLS)
            for address in URLS:
                templar.available_variables = {**templar.available_variables, "item": address}
                self.assertEqual(templar.template(probe["proxcloud_api"]["body"]),
                                 {**templar.template("{{ pc_provider_connection }}"), "apiUrl": address, "apiUrls": [],
                                  "tokenId": "proxcloud@pve!platform", "tokenSecret": "PLATFORM-TOKEN"})
            names = [t["name"] for t in PLAY["tasks"]]
            refuse = TASKS["Refuse a new address the platform token does not open"]
            self.assertEqual([names.index(t["name"]) - names.index(task["name"]) for t in (probe, refuse)], [-2, -1])
            for statuses, refused in (([200, 200], False), ([200, 400], True), ([400, 200], True), ([], False)):
                templar.available_variables = {**templar.available_variables, "pc_moved_provider": {"results": [{"status": n} for n in statuses]}}
                self.assertIs(templar.template("{{ " + refuse["when"] + " }}"), refused, statuses)
            body = templar.template(task["proxcloud_api"]["body"])
            self.assertEqual(body["secret"], {"tokenSecret": "PLATFORM-TOKEN"})
            # applyServiceConnectionBody overlays top-level config keys.
            row["config"].update(body["config"])
            self.assertEqual(row["config"]["custom"], {"retained": True})
            self.assertEqual(row["config"]["apiUrls"], URLS)
            self.assertEqual(row["config"]["caCert"], CA)
            self.assertIs(row["config"]["insecureTls"], False)
            templar, _ = self.render(directory, site, row=row, pin=None)
            self.assertFalse(templar.template("{{ " + task["when"] + " }}"))
            self.assertEqual(templar.template(probe["loop"]), [])

    def test_provider_update_refusal_shows_only_the_api_message(self):
        save = TASKS["Keep the configuration of an existing provider in line"]
        self.assertEqual(save["proxcloud_api"]["ok_status"], [200, 400])
        refusal = PLAY["tasks"][PLAY["tasks"].index(save) + 1]
        message = "Enter secret.mediaCAPITokenSecret again"
        for result, stop in (({"skipped": True}, False), ({"status": 200}, False),
                             ({"status": 400, "json": {"errors": {"message": message, "details": "private"}},
                               "invocation": "private"}, True)):
            templar = Templar(loader=DataLoader(), variables={save["register"]: result})
            self.assertIs(templar.template("{{ " + refusal["when"] + " }}"), stop)
            if stop:
                self.assertEqual(templar.template(refusal["ansible.builtin.fail"]["msg"]), message)

    def test_a_new_address_replaces_the_gateway_token(self):
        put, give, again = (TASKS[n] for n in ("Keep the configuration of an existing provider in line", "Give the provider the CSI gateway token",
                            "Make the portal's own block volumes token again (if this fails, press Turn on block volumes in the console)"))
        own, minted = "csi@pve!gateway", "csi@pve!gateway-0a1b2c3d"
        with tempfile.TemporaryDirectory() as directory:
            (Path(directory) / "token-platform").write_text("PLATFORM-TOKEN\n")
            _, initial = self.render(directory)
            for mode, token, moves, cleared, given, made in (
                    ("split", "", False, False, True, False), ("split", "", True, False, True, False),
                    ("split", own, False, False, False, False), ("split", own, True, True, True, False),
                    ("split", minted, False, False, False, False), ("split", minted, True, True, False, True),
                    ("plain", "", True, False, False, False), ("plain", minted, True, True, False, True)):
                row = {"id": "east", **copy.deepcopy(initial)}
                row["config"]["csiGatewayTokenId"] = token
                templar, _ = self.render(directory, {"portal_api_urls": URLS} if moves else None, row=row, pin=None)
                pc = {**templar.available_variables["pc"], "mode": mode}
                # What else the save holds depends on the mode and is not what this is about.
                templar.available_variables = {**templar.available_variables, "pc": pc, "provider_update": {}}
                case = (mode, token, moves)
                self.assertEqual(templar.template(put["proxcloud_api"]["body"])["config"], {"csiGatewayTokenId": ""} if cleared else {}, case)
                self.assertIs(templar.template("{{ " + give["when"] + " }}"), given, case)
                self.assertIs(templar.template("{{ " + again["when"] + " }}"), made, case)

    def test_new_address_is_one_the_provider_lacks(self):
        stored = {"apiUrl": URL + "/", "apiUrls": URLS}
        for connection, new in (({"apiUrl": URLS[0], "apiUrls": [URL + "/api2/json"]}, []), ({"apiUrl": URL.upper()}, []),
                                ({"apiUrl": URL, "apiUrls": None}, []),
                                ({"apiUrl": URL, "apiUrls": ["https://pve4.example.test:8006", "https://pve4.example.test:8006/api2/json"]}, ["https://pve4.example.test:8006"]),
                                ({"apiUrl": "https://pve1.example.test"}, ["https://pve1.example.test"]),
                                ({"apiUrl": URL.replace("https", "http")}, [URL.replace("https", "http")])):
            self.assertEqual(f.new_pve_addresses(stored, connection), new, connection)
        self.assertEqual(f.new_pve_addresses({"apiUrl": "https://pve.example.test"}, {"apiUrl": "https://pve.example.test:443"}), [])

    def test_same_name_collision_duplicate_and_malformed_rows_stop_before_connection_render(self):
        good = {"id": "fixture-id", "name": "Fixture", "type": "CLOUD", "config": {"provider": "proxmox"}}
        cases = [[{**good, "config": {"provider": kind}}] for kind in ("ceph-s3", "sandbox")]
        cases += [[good, copy.deepcopy(good)], [{**good, "type": "OTHER"}], [{**good, "id": ""}],
                  [{**good, "id": "../bad?DO-NOT-RENDER"}], [{**good, "config": None}],
                  [{**good, "config": "DO-NOT-RENDER"}], ["DO-NOT-RENDER"]]
        with tempfile.TemporaryDirectory() as directory:
            for rows in cases:
                with patch.object(f, "pve_connection", side_effect=AssertionError("must reject before connection")):
                    with self.assertRaises((AnsibleError, ValueError)) as failure:
                        self.render(directory, rows=rows)
                self.assertNotIn("DO-NOT-RENDER", str(failure.exception))
        self.assertEqual(f.registered_pve_provider([], "Fixture"), {})
        with self.assertRaisesRegex(ValueError, "uniquely named"):
            f.registered_pve_provider([], "Fixture", required=True)
        self.assertEqual(f.registered_pve_provider([good], "Fixture", required=True), good)
        self.assertIn("pc_registered_pve_provider(pc.provider.name, true)",
                      TASKS["Note the provider"]["ansible.builtin.set_fact"]["pc_service"])

    def test_secret_bearing_tasks_and_optional_defaults(self):
        for name in ("Note the existing provider before rendering its configuration", "Note the provider",
                     "Resolve the provider endpoints and certificate trust locally", "Register the Proxmox provider",
                     "Test the platform token at each new address of the provider", "Keep the configuration of an existing provider in line"):
            self.assertIs(TASKS[name]["no_log"], True, name)
        self.assertIsNone(DEFAULTS["pve"]["portal_api_urls"])
        self.assertIsNone(DEFAULTS["pve"]["cluster_ca"])
        self.assertEqual(DEFAULTS["pve"]["portal_api_url"], "")
        self.assertEqual(DEFAULTS["pve"]["fingerprint"], "")


if __name__ == "__main__":
    unittest.main(verbosity=2)
