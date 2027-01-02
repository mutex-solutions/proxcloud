#!/usr/bin/env python3
"""playbooks/71-remove-node.yml against a fake cluster: an API that answers and records, a directory in place of
/etc/pve, and pvecm and pvesh that only write down their call. What only the node has stops the run before anything is
changed, the power question comes before every change, and a dead node can be removed.

Run with the installer venv: python installer/tests/test_remove_node.py
"""
import json
import os
import shlex
import subprocess
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import yaml

INSTALLER = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(INSTALLER / "filter_plugins"))
from proxcloud import node_stock  # noqa: E402
from servers import next_server  # noqa: E402

IMPORTED = "proxcloud;pc-public;pc-img-debian-13;pc-v-202612010000;pc-src-0123456789ab;pc-tu-import"
STORES = [{"storage": "tank", "type": "zfspool"}, {"storage": "nas", "type": "nfs"}]


def guest(node, vmid, name="pc-ghcr-debian-13-os-20261201", tags=IMPORTED, pool="pc-templates", disk="tank:base-1-disk-0", template=True, kind="qemu-server"):
    conf = f"#a note\nname: {name}\nscsi0: {disk},size=3G\n" + ("template: 1\n" if template else "")
    # a snapshot repeats the keys of its time and says nothing of today
    conf += f"tags: {tags}\n\n[before]\nname: old\ntags: old\nscsi9: nas:vm-1-disk-9\n"
    return {"node": node, "vmid": vmid, "conf": conf, "pool": pool, "template": template, "name": name, "tags": tags, "kind": kind}


HERE, THERE = guest("pve3", 9301), guest("pve1", 9101)


def run(guests, off=False, state="offline", seen=None, member=True, node="pve3", added=None, present=True, worker_sees=None):
    """Runs the playbook; returns its exit code, its output, every change it asked for, and the files left in /etc/pve.
    state is what the API says of pve3, seen whether the member that does the work sees it online."""
    changes = []
    seen = state != "offline" if seen is None else seen
    dead = not seen
    members = ["pve1", "pve2"] + (["pve3"] if present else [])
    worker_members = ["pve1", "pve2"] + (["pve3"] if (present if worker_sees is None else worker_sees) else [])
    # a node that is down: Proxmox knows neither the name nor the template flag of its guests
    rows = [{k: g[k] for k in ("node", "vmid", "pool")} | ({} if dead and g["node"] == "pve3" else
            {"name": g["name"], "tags": g["tags"], "template": int(g["template"])}) for g in guests]
    answers = {"/storage": STORES, "/cluster/resources?type=vm": rows,
               "/nodes": [{"node": n, "status": state if n == "pve3" else "online"} for n in members]}

    class Proxmox(BaseHTTPRequestHandler):
        def reply(self):
            path = self.path.removeprefix("/api2/json")
            if self.command != "GET":
                changes.append(f"{self.command} {path}")
            down = dead and path.startswith("/nodes/pve3/")
            self.send_response(595 if down else 200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(json.dumps({"data": answers.get(path)}).encode())

        do_GET = do_POST = do_PUT = do_DELETE = reply

        def log_message(self, *_):
            pass

    server = ThreadingHTTPServer(("127.0.0.1", 0), Proxmox)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    with tempfile.TemporaryDirectory() as tmp:
        tmp = Path(tmp)
        for n in ("pve1", "pve2", "pve3"):
            for kind in ("qemu-server", "lxc"):
                (tmp / "pve/nodes" / n / kind).mkdir(parents=True)
        for g in guests:
            (tmp / "pve/nodes" / g["node"] / g["kind"] / f"{g['vmid']}.conf").write_text(g["conf"])
        (tmp / "pve/nodes/pve1/qemu-server/100-old.conf").write_text("name: old\n")  # Proxmox ignores it too
        (tmp / "pve/.members").write_text(json.dumps({"nodename": "pve1", "nodelist": {
            n: {"id": i, "online": int(n != "pve3" or seen)} for i, n in enumerate(worker_members, 1)}}))
        (tmp / "bin").mkdir()
        (tmp / "generated").mkdir()
        lock = tmp / "generated/servers.lock"
        published = tmp / "servers.yml"
        if added is not None:
            published.write_text(yaml.safe_dump(added))
        for tool in ("pvecm", "pvesh"):
            (tmp / "bin" / tool).write_text(f'#!/bin/sh\nif flock -n {lock} true; then exit 1; fi\necho {tool} "$@" >> {tmp}/calls\n')
            (tmp / "bin" / tool).chmod(0o755)
        # The first host does not answer and is no online member: the work goes to the next one.
        hosts = {"pve0": {"ansible_host": "127.0.0.1", "ansible_port": 1}} | {
            n: {"ansible_connection": "local", "ansible_python_interpreter": sys.executable} for n in (["pve3", "pve1"] if member else ["pve3"])}
        (tmp / "hosts.yml").write_text(json.dumps({"all": {"children": {"pve": {"hosts": hosts}}}}))
        extra = {"pc_node": node, "pc_site_dir": str(tmp), "pc_etc_pve": str(tmp / "pve"), "pc_node_is_off": off,
                 "pc_api": f"http://127.0.0.1:{server.server_port}/api2/json", "pc_vault": {"pve_token_id": "t", "pve_token_secret": "s"}}
        venv = Path(sys.executable).parent.parent
        done = subprocess.run(["make", "-o", str(venv / "bin/ansible-playbook"), "remove-node", f"VENV={venv}",
                               f"INVENTORY={tmp}", f"NODE={node}", "ARGS=-e " + shlex.quote(json.dumps(extra))],
                              capture_output=True, text=True, cwd=INSTALLER,
                              env={**os.environ, "ANSIBLE_CONFIG": str(INSTALLER / "ansible.cfg"), "PATH": f"{tmp}/bin:{os.environ['PATH']}"})
        if (tmp / "calls").exists():
            changes += (tmp / "calls").read_text().splitlines()
        left = sorted(int(f.stem) for f in (tmp / "pve").rglob("*.conf") if f.stem.isdigit())
        remaining = yaml.safe_load(published.read_text()) if published.exists() else None
    server.shutdown()
    server.server_close()
    return done.returncode, " ".join((done.stdout + done.stderr).split()), changes, left, remaining


PIPELINE = "proxcloud;pc-public;pc-img-debian-13;pc-v-2026120"
ON_NAS = guest("pve3", 9301, disk="nas:9301/base-9301-disk-0.qcow2")
STOPS = {
    "a customer's image": ([guest("pve3", 9400, "golden", pool="st-p1")], "template 9400 golden: pool st-p1, disks on tank (only on pve3)"),
    # Its tags come from the server it was made of, so they prove nothing.
    "a customer's image with the tags of an OS image": ([guest("pve3", 9301, pool="st-p1"), THERE], "pool st-p1"),
    "a customer's image as the other copy": ([HERE, guest("pve1", 9101, pool="st-p1")], "template 9301"),
    "the only copy": ([HERE], "pool pc-templates"),
    "two copies, both here": ([HERE, guest("pve3", 9302)], "template 9301"),
    "the only copy, on shared storage": ([ON_NAS], "nas (shared"),
    "a second copy on shared storage": ([ON_NAS, THERE], "nas (shared"),
    "a storage nobody knows": ([guest("pve3", 9301, disk="gone:base-9301-disk-0"), THERE], "gone (shared, or not known)"),
    "another build of the same OS": ([guest("pve3", 9301, tags=PIPELINE + "1"), guest("pve1", 9101, tags=PIPELINE + "2")], "template 9301"),
    "a build without a digest": ([guest("pve3", 9301, tags=PIPELINE + "1"), guest("pve1", 9101, tags=PIPELINE + "1")], "template 9301"),
    "another artifact": ([HERE, guest("pve1", 9101, tags=IMPORTED.replace("0123", "3210"))], "template 9301"),
    "a copy that is not published": ([HERE, guest("pve1", 9101, tags="proxcloud;pc-src-0123456789ab;pc-tu-import;pc-tu-staged")], "template 9301"),
    "a copy that is no template yet": ([HERE, guest("pve1", 9101, template=False)], "template 9301"),
    "a copy on a node that is down": ([HERE, guest("pve4", 9101)], "template 9301"),
    "a server": ([guest("pve3", 104, "web", pool="st-p1", template=False)], "server 104 web"),
    "a container": ([guest("pve3", 105, pool="", template=False, kind="lxc")], "container 105"),
}


def search(guests):
    """What the play's search prints for these guests."""
    return "\n".join(f"./{g['node']}/{g['kind']}/{g['vmid']}.conf{line}" for g in guests
                     for line in ["", *(f":{x}" for x in g["conf"].splitlines() if x and not x.startswith("#"))])


class RemoveNode(unittest.TestCase):
    def stops(self, guests, *says, **how):
        code, out, changes, left, _ = run(guests, **how)
        self.assertNotEqual(code, 0, out)
        self.assertEqual(changes, [], out)
        self.assertEqual(left, sorted(g["vmid"] for g in guests))
        for text in says:
            self.assertIn(text, out)
        return out

    def test_what_counts_as_a_copy(self):
        for name, (guests, says) in STOPS.items():
            with self.subTest(name):
                stock = node_stock(search(guests), "pve3", guests, STORES, ["pve1", "pve2", "pve3"])
                self.assertEqual(stock["copies"], [])
                self.assertIn(says, " ".join(stock["only"]))
        stock = node_stock(search([HERE, THERE]), "pve3", [HERE, THERE], STORES, ["pve1", "pve2"])
        self.assertEqual((stock["only"], [c["vmid"] for c in stock["copies"]]), ([], [9301]))
        self.assertEqual(node_stock("", "pve3", [], STORES, ["pve1"]), {"only": [], "copies": []})
        with self.assertRaises(ValueError):
            node_stock("grep: something else", "pve3", [], STORES, ["pve1"])

    def test_what_only_this_node_has_stops_the_run(self):
        guests = [guest("pve3", 104, "web", pool="st-p1", template=False), guest("pve3", 105, kind="lxc", template=False),
                  guest("pve3", 9400, "golden", pool="st-p1"), guest("pve3", 9302, pool=""), HERE, THERE]
        says = ["server 104 web", "container 105", "template 9400 golden", "pvesh set /pools/pc-templates --vms ID"]
        # `unknown`: it runs, but Proxmox has no statistics of it. A file moved now could start a disk on two nodes.
        out = self.stops(guests, *says, "qm migrate ID OTHER_NODE", state="unknown")
        self.assertNotIn("mv /etc/pve", out)
        self.stops(guests, *says, "/nodes/OTHER_NODE/qemu-server/", off=True)

    def test_the_power_question_comes_before_every_change(self):
        self.stops([HERE, THERE], "pc_node_is_off=true", state="online")
        for state in ("online", "unknown", "offline"):  # offline: only for the node behind the API
            with self.subTest(state):
                self.stops([HERE, THERE], "The cluster still sees pve3", off=True, state=state, seen=True)

    def test_a_node_that_is_off_is_removed(self):
        code, out, changes, left, _ = run([HERE, THERE], off=True)
        self.assertEqual(code, 0, out)
        self.assertEqual(changes, ["pvesh set /pools/pc-templates --vms 9301 --delete 1", "pvecm delnode pve3"])
        self.assertEqual(left, [9101])
        code, out, changes, left, _ = run([THERE], off=True)
        self.assertEqual((code, changes, left), (0, ["pvecm delnode pve3"], [9101]), out)

    def test_published_node_is_removed_only_after_confirmed_cluster_removal(self):
        neighbor = {"ansible_host": "192.0.2.4"}
        added = {"all": {"children": {"pve": {"hosts": {"pve3": {"ansible_host": "192.0.2.3"}, "pve4": neighbor}}}}}
        for how in ({"off": True}, {"present": False}):
            code, out, changes, _, remaining = run([THERE], added=added, **how)
            self.assertEqual(code, 0, out)
            self.assertEqual(changes, ["pvecm delnode pve3"] if how.get("off") else [])
            self.assertEqual(remaining["all"]["children"]["pve"]["hosts"], {"pve4": neighbor})
            replacement = dict(id="host-2", node="pve3", address="192.0.2.9", serial="s", data_mac="m",
                               root_disk="d", state="installed")
            self.assertEqual(next_server([replacement], {}, {"pve": ["pve1"], "all": []}, {}, {}, remaining),
                             dict(replacement, member="pve1"))
        for how in ({}, {"present": False, "worker_sees": True}):
            code, out, changes, _, remaining = run([THERE], added=added, **how)
            self.assertNotEqual(code, 0, out)
            self.assertEqual((changes, remaining), ([], added))

    def test_wrong_calls_stop_first(self):
        self.stops([THERE], "not a member", off=True, node="pve9")
        self.stops([THERE], "inventory group `pve`", off=True, member=False)


if __name__ == "__main__":
    unittest.main()
