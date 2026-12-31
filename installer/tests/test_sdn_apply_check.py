#!/usr/bin/env python3
"""tasks/sdn-apply-check.yml against a fake Proxmox: it reads and never writes, passes a clean site, and stops on a leg
that was added by hand and on a node that does not answer. And every SDN apply of a playbook has it before its first
SDN write. What the check decides is tests/test_filters.py. The wait for an apply asks the node that runs it.

Run with the installer venv: python installer/tests/test_sdn_apply_check.py
"""
import json
import os
import re
import subprocess
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import quote

INSTALLER = Path(__file__).resolve().parent.parent
PLAYBOOKS = INSTALLER / "playbooks"
CHECK = "tasks/sdn-apply-check.yml"


def run(answers, tasks=CHECK, **variables):
    """Runs the tasks against these answers (path -> body; None = 595) and returns the exit code, output and requests."""
    asked = []

    class Proxmox(BaseHTTPRequestHandler):
        def reply(self):
            asked.append(f"{self.command} {self.path.removeprefix('/api2/json')}")
            body = answers.get(self.path.removeprefix("/api2/json"))
            self.send_response(595 if body is None else 200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(json.dumps(body).encode())

        do_GET = do_POST = do_PUT = do_DELETE = reply

        def log_message(self, *_):
            pass

    server = ThreadingHTTPServer(("127.0.0.1", 0), Proxmox)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    play = [{"hosts": "localhost", "connection": "local", "gather_facts": False,
             "module_defaults": {"ansible.builtin.uri": {"return_content": True}},
             "vars": {"pc_api": f"http://127.0.0.1:{server.server_port}/api2/json",
                      "pc": {"services": {"network": {"bridge": "plat140"}}, "network": {"default_zone": "overlay"}}, **variables},
             "tasks": [{"ansible.builtin.include_tasks": str(PLAYBOOKS / tasks)}]}]
    with tempfile.TemporaryDirectory() as tmp:
        book = Path(tmp) / "play.yml"
        book.write_text(json.dumps(play))
        env = {**os.environ, "ANSIBLE_CONFIG": str(INSTALLER / "ansible.cfg"), "ANSIBLE_FILTER_PLUGINS": str(INSTALLER / "filter_plugins")}
        done = subprocess.run([str(Path(sys.executable).parent / "ansible-playbook"), "-i", "localhost,", str(book)],
                              capture_output=True, text=True, env=env, cwd=INSTALLER)
    server.shutdown()
    server.server_close()
    return done.returncode, " ".join((done.stdout + done.stderr).split()), asked  # Ansible wraps a long message


def site(leg=False):
    row = {"vnet": "plat140", "status": "error", "statusmsg": "error plat140"} if leg else {"vnet": "plat140", "status": "available"}
    return {
        "/nodes": {"data": [{"node": "pve2", "status": "unknown"}, {"node": "pve1", "status": "online"}, {"node": "pve3", "status": "offline"}]},
        "/cluster/sdn/zones?pending=1": {"data": [{"zone": "lan", "type": "vlan"}, {"zone": "overlay", "type": "evpn"}]},
        "/cluster/sdn/vnets?pending=1": {"data": [{"vnet": "plat140", "zone": "lan"}]},
        "/nodes/pve1/network": {"data": [], "changes": None}, "/nodes/pve2/network": {"data": []},
        "/nodes/pve1/sdn/zones/lan/content": {"data": [{"vnet": "plat140", "status": "available"}]},
        "/nodes/pve2/sdn/zones/lan/content": {"data": [row]},
    }


class SDNApplyCheck(unittest.TestCase):
    def test_against_a_fake_proxmox(self):
        code, out, asked = run(site())
        self.assertEqual(code, 0, out)
        self.assertEqual(sorted(asked), sorted(f"GET {path}" for path in site()))  # each once, and not the offline node
        code, out, asked = run(site(leg=True))
        self.assertNotEqual(code, 0, out)
        self.assertRegex(out, r"error plat140.*on node pve2:.*Run the node leg command")
        self.assertFalse([a for a in asked if not a.startswith("GET ")], asked)
        code, out, _ = run({**site(), "/nodes/pve2/network": None})
        self.assertNotEqual(code, 0, out)
        self.assertIn("/nodes/pve2/network", out)

    def test_the_wait_asks_the_node_that_runs_the_task(self):
        upid = "UPID:pve2:0003C2F1:01A2B3C4:69550000:reloadnetworkall::root@pam:"
        for exitstatus, ok in (("OK", True), ("command failed", False)):
            # Only pve2 has the task; another node answers an error, as Proxmox does with "no such task".
            path = f"/nodes/pve2/tasks/{quote(upid)}/status"
            code, out, asked = run({path: {"data": {"status": "stopped", "exitstatus": exitstatus}}}, "tasks/pve-wait.yml",
                                   wait_upid=upid, pc_nodes=["pve1", "pve2"])
            self.assertEqual(code == 0, ok, out)
            self.assertEqual(asked, [f"GET {path}"])
        # The callers cannot name another node.
        for book in PLAYBOOKS.rglob("*.yml"):
            self.assertNotIn("wait_node", book.read_text(), book.name)

    def test_it_stands_before_every_sdn_apply(self):
        applies = 0
        for book in sorted(PLAYBOOKS.glob("*.yml")):
            text = book.read_text()
            # an apply counts from the one before it: the check must stand between the two
            parts = re.split(r'/cluster/sdn", method: PUT', text)
            applies += len(parts) - 1
            for part in parts[:-1]:
                self.assertIn(CHECK, part, f"{book.name}: an SDN apply without the check before it")
                write = re.search(r"cluster/sdn/[^\n]*\n\s*method: (POST|PUT|DELETE)", part)
                self.assertFalse(write and write.start() < part.index(CHECK), f"{book.name}: SDN is written before the check")
        self.assertEqual(applies, 3)


if __name__ == "__main__":
    unittest.main()
