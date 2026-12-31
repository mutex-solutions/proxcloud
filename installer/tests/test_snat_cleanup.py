#!/usr/bin/env python3
"""playbooks/files/proxcloud-snat-cleanup.py on the texts of a node, and playbooks/snat-cleanup.yml with stand-ins for nodes.

Run with the installer venv: python installer/tests/test_snat_cleanup.py
"""
import fcntl
import importlib.util
import json
import os
import subprocess
import sys
import tempfile
import unittest
from ipaddress import IPv4Network
from pathlib import Path
from unittest.mock import patch

import yaml

INSTALLER = Path(__file__).resolve().parent.parent
PLAYBOOKS = INSTALLER / "playbooks"
SCRIPT = PLAYBOOKS / "files/proxcloud-snat-cleanup.py"
spec = importlib.util.spec_from_file_location("cleanup", SCRIPT)
c = importlib.util.module_from_spec(spec)
spec.loader.exec_module(c)

POOL = IPv4Network("10.100.0.0/16")
RULE = "-A POSTROUTING -s %s -o %s -j %s"
SNAT = "SNAT --to-source 192.0.2.11"
# As Proxmox writes it: one subnet with SNAT (older releases quote the range), one without, and one of a zone with a VRF.
SDN = """#version:42

auto va
iface va
\taddress 10.100.1.1/24
\tpost-up iptables -t nat -A POSTROUTING -s '10.100.1.0/24' -o vmbr0 -j SNAT --to-source 192.0.2.11
\tpost-down iptables -t nat -D POSTROUTING -s '10.100.1.0/24' -o vmbr0 -j SNAT --to-source 192.0.2.11
\tpost-up iptables -t raw -I PREROUTING -i fwbr+ -j CT --zone 1
\tpost-up ip6tables -t nat -A POSTROUTING -s fd00:1::/64 -o vmbr0 -j SNAT --to-source 2001:db8::1
\tbridge_ports none

auto vb
iface vb
\taddress 10.100.2.1/24

auto vc
iface vc
\tpost-up iptables -t nat -A POSTROUTING -s 10.100.3.0/24 -o up1 -j MASQUERADE
"""
OTHERS = [
    "-P POSTROUTING ACCEPT",
    RULE % ("10.110.0.0/24", "vmbr0", "SNAT --to-source 192.0.2.50"),  # the sandbox's, outside the pool
    "-A POSTROUTING -s 10.100.0.0/16 -d 198.51.100.0/24 -o plat140 -j SNAT --to-source 198.51.100.2",  # a node leg
    "-A POSTROUTING -s 10.100.0.0/16 -o plat140 -m iprange --dst-range 198.51.100.9-198.51.100.19 -j " + SNAT,
    "-A POSTROUTING -s 10.100.9.0/24 -o vmbr0 -m comment --comment mine -j " + SNAT,
    "-A POSTROUTING ! -s 10.100.9.0/24 -o vmbr0 -j MASQUERADE",
    "-A POSTROUTING -s 10.100.9.0/24 -o vmbr0 -j MASQUERADE --random",
    RULE % ("10.0.0.0/8", "vmbr0", SNAT),  # wider than the pool
]


def pairs(live, sdn=SDN, pools=(POOL,)):
    extra, closed = c.plan("\n".join(live), sdn, pools)
    return {(str(r[0]), r[1], r[2]): n for r, n in extra}, [str(r[0]) for r in closed]


class PlanTests(unittest.TestCase):
    def test_switched_off_and_deleted_subnets_lose_every_copy(self):
        off, deleted = (RULE % (s, "vmbr0", SNAT) for s in ("10.100.2.0/24", "10.100.7.0/24"))
        extra, closed = pairs([*OTHERS, off, deleted, off])
        self.assertEqual(extra, {("10.100.2.0/24", "vmbr0", SNAT): 2, ("10.100.7.0/24", "vmbr0", SNAT): 1})
        self.assertEqual(sorted(closed), ["10.100.2.0/24", "10.100.7.0/24"])

    def test_a_rule_that_the_file_has_keeps_one_copy(self):
        on, vrf = RULE % ("10.100.1.0/24", "vmbr0", SNAT), RULE % ("10.100.3.0/24", "up1", "MASQUERADE")
        self.assertEqual(pairs([on, vrf, *OTHERS]), ({}, []))
        self.assertEqual(pairs([on, vrf, on, on, *OTHERS]), ({("10.100.1.0/24", "vmbr0", SNAT): 2}, []))

    def test_an_old_address_of_the_node_goes_and_cuts_nothing(self):
        old = RULE % ("10.100.1.0/24", "vmbr0", "SNAT --to-source 192.0.2.99")
        self.assertEqual(pairs([old]), ({("10.100.1.0/24", "vmbr0", "SNAT --to-source 192.0.2.99"): 1}, []))

    def test_only_the_pools_given(self):
        rule = RULE % ("10.201.1.0/24", "vmbr0", SNAT)
        self.assertEqual(pairs([rule]), ({}, []))
        self.assertEqual(pairs([rule], pools=[POOL, IPv4Network("10.201.0.0/16")])[1], ["10.201.1.0/24"])

    def test_a_file_that_is_not_understood_changes_nothing(self):
        live = [RULE % ("10.100.1.0/24", "vmbr0", SNAT)]
        for bad in ("", "auto va\n", SDN.replace("iptables -t nat -A", "iptables -w -t nat -A"), SDN.replace("post-up iptables -t nat", "up iptables -t nat")):
            with self.subTest(bad[:20]), self.assertRaises(SystemExit):
                pairs(live, bad)


class NodeTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.calls = self.root / "calls"
        self.live = "\n".join([*OTHERS, RULE % ("10.100.2.0/24", "vmbr0", SNAT), RULE % ("10.100.3.0/24", "up1", "MASQUERADE"),
                               RULE % ("10.100.4.0/24", "up1", "MASQUERADE")])
        for name in ("iptables", "conntrack", "systemctl"):
            stub = self.root / name
            stub.write_text('#!/bin/sh\necho "%s $*" >> "$CALLS"\ncase "$*" in *" -S "*) printf "%%s\\n" "$LIVE";; esac\n' % name)
            stub.chmod(0o755)
        (self.root / "sdn").write_text(SDN)
        env = {"PATH": f"{self.root}:{os.environ['PATH']}", "CALLS": str(self.calls), "LIVE": self.live}
        for p in (patch.dict(os.environ, env), patch.object(c, "SDN", str(self.root / "sdn")),
                  patch.object(c, "LOCK", str(self.root / "lock")), patch.object(c, "UNITS", str(self.root)), patch("builtins.print")):
            p.start()
            self.addCleanup(p.stop)

    def called(self):
        return self.calls.read_text().splitlines() if self.calls.exists() else []

    def test_a_pass_deletes_the_rule_and_ends_only_what_it_translated(self):
        c.main(["10.100.0.0/16"])
        self.assertEqual(self.called(), [
            "iptables -w -t nat -S POSTROUTING",
            "iptables -w -t nat -D POSTROUTING -s 10.100.2.0/24 -o vmbr0 -j " + SNAT,
            "iptables -w -t nat -D POSTROUTING -s 10.100.4.0/24 -o up1 -j MASQUERADE",
            "conntrack -D --orig-src 10.100.2.0/24 --reply-dst 192.0.2.11",
            "conntrack -D --orig-src 10.100.4.0/24 --src-nat",
        ])

    def test_no_effect_without_the_file(self):
        (self.root / "sdn").unlink()
        c.main(["10.100.0.0/16"])
        self.assertEqual(self.called(), ["iptables -w -t nat -S POSTROUTING"])

    def test_no_effect_while_an_apply_runs(self):
        with open(self.root / "lock", "w") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            c.main(["10.100.0.0/16"])
            self.assertEqual(self.called(), [])
        c.main(["10.100.0.0/16"])
        self.assertIn("-D POSTROUTING", " ".join(self.called()))

    def test_a_pool_is_needed(self):
        for args in ([], ["--install"]):
            with self.assertRaises(SystemExit):
                c.main(args)
        with self.assertRaises(ValueError):
            c.main(["--install", "10.100.0.0/16; reboot"])
        self.assertEqual(self.called(), [])

    def test_a_pool_with_host_bits_is_masked(self):
        c.main(["--install", "10.100.0.1/16"])
        self.assertIn("ExecStart=/usr/bin/python3 %s 10.100.0.0/16\n" % SCRIPT, (self.root / "proxcloud-snat-cleanup.service").read_text())

    def test_install_writes_the_units_once(self):
        for _ in range(2):
            with patch("builtins.print") as said:
                c.main(["--install", "10.100.0.0/16", "10.201.0.0/16"])
        self.assertFalse(said.called)
        self.assertIn("ExecStart=/usr/bin/python3 %s 10.100.0.0/16 10.201.0.0/16\n" % SCRIPT, (self.root / "proxcloud-snat-cleanup.service").read_text())
        self.assertIn("OnUnitActiveSec=30s", (self.root / "proxcloud-snat-cleanup.timer").read_text())
        self.assertEqual(self.called()[-1], "systemctl start proxcloud-snat-cleanup.service")


class PlaybookTests(unittest.TestCase):
    def test_install_upgrade_services_and_add_node_run_it(self):
        for book in ("60-register.yml", "70-add-node.yml"):  # site.yml and `make upgrade` have stage 60
            plays = [p.get("import_playbook") for p in yaml.safe_load((PLAYBOOKS / book).read_text())]
            self.assertEqual(plays.count("snat-cleanup.yml"), 1, book)
        self.assertRegex((INSTALLER / "Makefile").read_text(), r"(?m)^services: .*50-services-cluster\.yml playbooks/snat-cleanup\.yml ")

    def test_installs_where_it_can_and_names_the_other_nodes(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for name, body in (("hostname", "echo pve1"), ("id", "echo 0"), ("systemctl", f'echo "$*" >> {root}/systemctl.log')):
                (root / name).write_text(f"#!/bin/sh\n{body}\n")
                (root / name).chmod(0o755)
            (root / "files").mkdir()
            (root / "files" / SCRIPT.name).write_text(SCRIPT.read_text().replace("/etc/systemd/system", str(root)))
            plays = yaml.safe_load((PLAYBOOKS / "snat-cleanup.yml").read_text().replace("/usr/local/sbin", str(root)))
            plays[0]["environment"] = {"PATH": f"{root}:/usr/bin:/bin"}
            (root / "play.yml").write_text(yaml.safe_dump(plays))
            local = {"ansible_connection": "local", "ansible_python_interpreter": sys.executable}
            hosts = {"first": local, "away": {"ansible_host": "127.0.0.1", "ansible_port": 1, "ansible_connection": "ssh", "ansible_ssh_timeout": 1}}
            (root / "hosts.yml").write_text(yaml.safe_dump({"all": {"hosts": {"localhost": local}, "children": {"pve": {"hosts": hosts}}}}))
            done = subprocess.run([str(Path(sys.executable).parent / "ansible-playbook"), "-i", root / "hosts.yml", root / "play.yml", "-e",
                                   json.dumps({"pc": {"network": {"cidr_pool": "10.100.0.0/16"}}, "pc_nodes": ["pve1", "away"]})],
                                  capture_output=True, text=True, timeout=60, env={**os.environ, "ANSIBLE_CONFIG": str(INSTALLER / "ansible.cfg")})
            self.assertEqual(done.returncode, 0, done.stdout + done.stderr)
            self.assertIn("proxcloud-snat-cleanup.py 10.100.0.0/16", (root / "proxcloud-snat-cleanup.service").read_text())
            self.assertIn("restart proxcloud-snat-cleanup.timer", (root / "systemctl.log").read_text())
            self.assertIn("was not installed on away", done.stdout)
            self.assertNotIn("was not installed on pve1", done.stdout)


if __name__ == "__main__":
    unittest.main()
