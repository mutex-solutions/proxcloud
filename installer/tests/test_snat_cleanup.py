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


class NodeCase(unittest.TestCase):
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
                  patch.object(c, "LOCK", str(self.root / "lock")),
                  patch.object(c, "CLUSTER", str(self.root / "cluster.fw")), patch.object(c, "UNITS", str(self.root)), patch("builtins.print")):
            p.start()
            self.addCleanup(p.stop)

    def called(self):
        return self.calls.read_text().splitlines() if self.calls.exists() else []


class NodeTests(NodeCase):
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


# As Proxmox writes it. 10.100.1.0/24 and 10.100.3.0/24 are of one project, 10.100.2.0/24 is the other side of the peering.
MARK = "|FORWARD DROP -source 10.100.1.0/24 -dest 10.100.2.0/24 -log nolog # proxcloud:peering-ended:p1"
ACCEPT = "FORWARD ACCEPT -source %s -dest %s -log nolog # proxcloud:isolation:%s"
PROJECTS = [ACCEPT % (2 * ("10.100.1.0/24,10.100.3.0/24",) + ("a",)), ACCEPT % ("10.100.2.0/24", "10.100.2.0/24", "b")]
PEERED = ACCEPT % (2 * ("10.100.1.0/24,10.100.2.0/24",) + ("a",))
DROP = "FORWARD DROP -source 10.100.0.0/16 -dest 10.100.0.0/16 -log nolog # proxcloud:isolation"
FLOW = "tcp      6 431999 ESTABLISHED src=%s dst=%s sport=40000 dport=22 src=%s dst=%s sport=22 dport=40000 [ASSURED] mark=0 use=1"


def cluster(*rules):
    return "\n".join(["[OPTIONS]", "", "enable: 1", "", "[RULES]", "", *rules, "", "[group web] # proxcloud", "", "IN ACCEPT -p tcp -dport 80", ""])


def texts(rules):
    return [tuple([str(n) for n in side] for side in rule) for rule in rules]


class ClusterFileTests(unittest.TestCase):
    def test_markers(self):
        split = MARK.replace("10.100.1.0/24", "10.100.5.7,10.100.6.0/24").replace(" -log nolog", "")
        self.assertEqual(texts(c.ended(cluster(MARK, *PROJECTS, DROP, split))),
                         [(["10.100.1.0/24"], ["10.100.2.0/24"]), (["10.100.5.7/32", "10.100.6.0/24"], ["10.100.2.0/24"])])

    def test_what_is_no_marker(self):
        for name, rule in {
            "enabled": MARK[1:], "an ACCEPT": MARK.replace("DROP", "ACCEPT"), "an IN rule": MARK.replace("FORWARD", "IN"),
            "another comment": MARK.replace("peering-ended", "isolation"), "named later in the comment": MARK.replace("# ", "# was "),
            "no comment": MARK.split(" #")[0], "no source": MARK.replace("-source 10.100.1.0/24 ", ""),
            "no destination": MARK.replace("-dest 10.100.2.0/24 ", ""), "a protocol": MARK.replace("-log nolog", "-p tcp"),
            "an unknown option": MARK.replace("-log nolog", "-new 1"), "an option without a value": MARK.replace("-log nolog", "-log"),
            "an alias": MARK.replace("10.100.1.0/24", "dc/net"), "a span": MARK.replace("10.100.1.0/24", "10.100.1.4-10.100.1.9"), "IPv6": MARK.replace("10.100.1.0/24", "fd00::/64"),
            "a comment with other line separators": "IN ACCEPT # x\u2028" + MARK + "\r" + MARK,
        }.items():
            with self.subTest(name):
                self.assertEqual(c.ended(cluster(rule)), [])
        self.assertEqual(c.ended(cluster().replace("IN ACCEPT -p tcp", MARK + "\nIN ACCEPT -p tcp")), [], "in a group")

    def test_grants(self):
        own = "FORWARD ACCEPT -source 10.100.1.9 # mine"
        bad = [PEERED.replace("-log nolog", o) for o in ("-p tcp", "-p tcp -dport 22", "-sport 22", "-icmp-type any", "-new 1")]
        bad += ["|" + PEERED, PEERED.replace("FORWARD", "IN"), PEERED.replace("ACCEPT", "ACCEPT -i vmbr0"),
                PEERED.replace("ACCEPT", "SSH(ACCEPT)"), PEERED.replace("-source 10", "-source +dc/10"), DROP]
        bad += [own.replace("10.100.1.9", span) for span in ("10.100.1.9-10.100.1.4", "10.100.1.4-", "10.100.1.4-9", "fd00::1-fd00::2")]
        self.assertEqual(texts(c.grants(cluster(PEERED, own, *bad))),
                         [(["10.100.1.0/24", "10.100.2.0/24"],) * 2, (["10.100.1.9/32"], ["0.0.0.0/0"])])
        self.assertEqual(texts(c.grants(cluster("FORWARD ACCEPT -source 10.100.1.4-10.100.1.9,10.100.3.0/24 -dest 10.100.2.6"))),
                         [(["10.100.1.4/30", "10.100.1.8/31", "10.100.3.0/24"], ["10.100.2.6/32"])])


class EndedPeeringTests(NodeCase):
    """A pass with a cluster.fw and a list of connections, after the SNAT part has nothing to do."""
    FLOWS = [("10.100.1.5", "10.100.2.6"), ("10.100.1.5", "10.100.2.6"), ("10.100.2.7", "10.100.1.5"), ("10.100.1.5", "10.100.3.8"),
             ("10.100.2.6", "10.100.2.7"), ("10.100.1.5", "192.0.2.80"), ("192.0.2.80", "10.100.2.6"), ("10.100.3.8", "10.100.2.6")]
    READ, END = "conntrack -L -f ipv4", "conntrack -D --orig-src %s --orig-dst %s"
    BOTH = [READ, END % ("10.100.1.5", "10.100.2.6"), END % ("10.100.2.7", "10.100.1.5")]

    def setUp(self):
        super().setUp()
        os.environ["LIVE"] = ""
        os.environ["FLOWS"] = "\n".join(FLOW % (a, b, b, a) for a, b in self.FLOWS)
        (self.root / "conntrack").write_text(
            '#!/bin/sh\necho "conntrack $*" >> "$CALLS"\n[ "$1" != "$AT" ] || eval "$CHANGE"\n[ "$1" != -L ] || { printf "%s\\n" "$FLOWS"; exit ${READS:-0}; }\n'
            'echo "conntrack v1.4.8 (conntrack-tools): ${SAYS:-1 flow entries have been deleted.}" >&2\nexit ${ENDS:-0}\n')

    def run_pass(self, *rules):
        """The conntrack calls of one pass."""
        (self.root / "cluster.fw").write_text(cluster(*rules))
        self.calls.unlink(missing_ok=True)
        try:
            c.main(["10.100.0.0/16"])
        finally:
            self.flows = [call for call in self.called() if call.startswith("conntrack")]
        return self.flows

    def test_the_first_pass_ends_the_flows_of_both_directions_and_no_others(self):
        self.assertEqual(self.run_pass(MARK, *PROJECTS, DROP), self.BOTH)

    def test_a_rebuild_of_the_project_rules_ends_nothing_of_a_project(self):
        self.assertEqual(self.run_pass(MARK, DROP), self.BOTH)

    def test_nothing_is_read_without_a_marker(self):
        with patch("builtins.print") as said:
            for rules in ([DROP], [*PROJECTS, DROP], [PEERED, *PROJECTS, DROP], [MARK[1:], DROP]):
                self.assertEqual(self.run_pass(*rules), [])
        self.assertFalse(said.called)

    def test_flows_that_a_rule_allows_again_stay(self):
        self.assertEqual(self.run_pass(MARK, PEERED, *PROJECTS, DROP), [self.READ])
        one_way = ACCEPT % ("10.100.2.0/24", "10.100.1.0/24", "a")
        self.assertEqual(self.run_pass(MARK, one_way, *PROJECTS, DROP), self.BOTH[:2])
        self.assertEqual(self.run_pass(MARK, PEERED.replace("-log nolog", "-p udp"), DROP), self.BOTH)

    def test_flows_that_a_span_of_addresses_allows_stay(self):
        os.environ["FLOWS"] = "\n".join(FLOW % (a, "10.100.2.6", "10.100.2.6", a) for a in ("10.100.1.3", "10.100.1.4", "10.100.1.9", "10.100.1.10"))
        self.assertEqual(self.run_pass(MARK, "FORWARD ACCEPT -source 10.100.1.4-10.100.1.9 -dest 10.100.2.6", DROP),
                         [self.READ, self.END % ("10.100.1.10", "10.100.2.6"), self.END % ("10.100.1.3", "10.100.2.6")])

    def test_rules_that_change_during_the_pass_count(self):
        new, path = self.root / "new.fw", self.root / "cluster.fw"
        for name, rules, at, calls in (
            ("allowed while the connections are read", [MARK, PEERED, DROP], "-L", self.BOTH[:1]),
            ("no longer marked", [DROP], "-L", self.BOTH[:1]),
            ("not readable any more", None, "-L", self.BOTH[:1]),
            ("another rule", [MARK, *PROJECTS, DROP], "-L", self.BOTH),
            ("allowed after the first end", [MARK, PEERED, DROP], "-D", self.BOTH[:2]),
        ):
            new.write_text(cluster(*rules or []))
            change = f"cp {new} {path}" if rules else f"rm {path}"
            with self.subTest(name), patch.dict(os.environ, {"AT": at, "CHANGE": change}):
                self.assertEqual(self.run_pass(MARK, DROP), calls)

    def test_a_failure_is_logged_and_tried_again(self):
        for env, calls in (({"ENDS": "1", "SAYS": "Operation failed"}, self.BOTH), ({"READS": "1"}, self.BOTH[:1])):
            with self.subTest(env), patch.dict(os.environ, env), patch("builtins.print") as said:
                with self.assertRaises(SystemExit) as stop:
                    self.run_pass(MARK, DROP)
                self.assertEqual((stop.exception.code, self.flows), (1, calls))
                self.assertTrue(said.called)
            self.assertEqual(self.run_pass(MARK, DROP), self.BOTH)

    def test_a_flow_that_closed_by_itself_is_no_failure(self):
        with patch.dict(os.environ, {"ENDS": "1", "SAYS": "0 flow entries have been deleted."}), patch("builtins.print") as said:
            self.assertEqual(self.run_pass(MARK, DROP), self.BOTH)
        self.assertFalse(said.called)

    def test_it_runs_when_the_snat_part_stops_or_has_nothing_to_do(self):
        (self.root / "sdn").write_text("auto va\n")
        with self.assertRaisesRegex(SystemExit, "nothing is changed"):
            self.run_pass(MARK, DROP)
        self.assertEqual(self.flows, self.BOTH)
        (self.root / "sdn").unlink()
        self.assertEqual(self.run_pass(MARK, DROP), self.BOTH)

    def test_a_failure_here_does_not_stop_the_snat_part(self):
        os.environ.update(LIVE=self.live, ENDS="1", SAYS="Operation failed")
        with self.assertRaises(SystemExit):
            self.run_pass(MARK, DROP)
        self.assertEqual(len([call for call in self.called() if " -D POSTROUTING" in call]), 2)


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
