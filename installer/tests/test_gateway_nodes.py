#!/usr/bin/env python3
"""playbooks/files/proxcloud-gateway-nodes.sh with stand-ins for nft and systemctl, and the reminder of 70-add-node.yml.

Run with the installer venv: python installer/tests/test_gateway_nodes.py
"""
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

import yaml

INSTALLER = Path(__file__).resolve().parent.parent
SCRIPT = INSTALLER / "playbooks/files/proxcloud-gateway-nodes.sh"
RULES = """table bridge proxcloud_xfw
delete table bridge proxcloud_xfw
table bridge proxcloud_xfw {
	chain zone {
		type filter hook prerouting priority -320; policy accept;
		meta ibrname "xfw*" meta protocol { ip, ip6 } ct zone set 65099
	}
	chain input {
		type filter hook input priority -300; policy accept;
		meta ibrname "xfw*" counter drop
	}
	chain output {
		type filter hook output priority -300; policy accept;
		meta obrname "xfw*" counter drop
	}
}
"""
# As nft 1.1.3 prints the loaded table with -y -s.
LOADED = RULES.split("\n", 2)[2].replace("\t}\n\tchain", "\t}\n\n\tchain")
NFT = """#!/bin/sh
echo "nft $*" >> "$ROOT/calls"
case "$*" in
  "-c -f "*) [ ! -e "$ROOT/refuse" ] || { echo "Error: syntax error" >&2; exit 1; } ;;
  "list tables bridge") echo "table bridge other"; [ ! -e "$ROOT/loaded" ] || echo "table bridge proxcloud_xfw" ;;
  "-y -s list table bridge proxcloud_xfw")
    [ -e "$ROOT/loaded" ] || { echo "Error: No such file or directory" >&2; exit 1; }
    cat "$ROOT/loaded" ;;
  *) exit 9 ;;
esac
"""
SYSTEMCTL = """#!/bin/sh
echo "systemctl $*" >> "$ROOT/calls"
case "$1" in
  restart) cp "$ROOT/would-load" "$ROOT/loaded"; echo active > "$ROOT/is-active" ;;
  enable) echo enabled > "$ROOT/is-enabled" ;;
  is-active) cat "$ROOT/is-active"; grep -qx active "$ROOT/is-active" ;;
  is-enabled) cat "$ROOT/is-enabled"; grep -qx enabled "$ROOT/is-enabled" ;;
esac
"""


class NodeTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        (self.root / "bin").mkdir()
        for name, body in (("nft", NFT), ("systemctl", SYSTEMCTL), ("id", '#!/bin/sh\necho "${FAKE_UID:-0}"\n'), ("hostname", "#!/bin/sh\necho pve1\n")):
            (self.root / "bin" / name).write_text(body)
            (self.root / "bin" / name).chmod(0o755)
        (self.root / "etc/pve").mkdir(parents=True)
        (self.root / "would-load").write_text(LOADED)
        (self.root / "is-active").write_text("inactive\n")
        (self.root / "is-enabled").write_text("disabled\n")
        # The same script with the paths of a temporary root.
        self.text = SCRIPT.read_text()
        for path in ("/etc/proxcloud/", "/etc/systemd/", "/etc/pve", "/usr/local/sbin/"):
            self.assertIn(path, self.text)
            self.text = self.text.replace(path, f"{self.root}{path}")
        self.rules, self.unit, self.copy = (self.root / p for p in (
            "etc/proxcloud/gateway-nodes.nft", "etc/systemd/system/proxcloud-gateway-nodes.service", "usr/local/sbin/proxcloud-gateway-nodes.sh"))

    def run_it(self, *args, copy=False, **env):
        """As the documents say, `bash -s install < file`, or the copy on the node."""
        command = [str(self.copy), *args] if copy else ["bash", "-s", *args]
        return subprocess.run(command, input=None if copy else self.text, capture_output=True, text=True, timeout=30,
                              env={"PATH": f"{self.root}/bin:/usr/bin:/bin", "ROOT": str(self.root), **env})

    def written(self):
        return {p.relative_to(self.root): (p.read_text(), p.stat().st_mode & 0o777)
                for top in ("etc", "usr") for p in (self.root / top).rglob("*") if p.is_file()}

    def calls(self):
        calls = self.root / "calls"
        return calls.read_text().splitlines() if calls.exists() else []

    def test_syntax(self):
        subprocess.run(["bash", "-n", SCRIPT], check=True, timeout=30)

    def test_install_writes_three_files_and_runs_again_without_a_difference(self):
        done = self.run_it("install")
        self.assertEqual(done.returncode, 0, done.stdout + done.stderr)
        self.assertEqual(done.stdout, "pve1: ok, the gateway rules are loaded\n")
        first = self.written()
        self.assertEqual({p.name: mode for p, (_, mode) in first.items()},
                         {self.rules.name: 0o644, self.unit.name: 0o644, self.copy.name: 0o755})
        self.assertEqual(self.rules.read_text().split("\n", 1)[1], RULES)
        for line in ("After=nftables.service", "PartOf=nftables.service", "ReloadPropagatedFrom=nftables.service", "Before=pve-guests.service",
                     "Type=oneshot", "RemainAfterExit=yes", f"ExecStart=/usr/sbin/nft -f {self.rules}", f"ExecReload=/usr/sbin/nft -f {self.rules}"):
            self.assertIn(line, self.unit.read_text().splitlines())
        self.assertRegex(self.unit.read_text(), r"(?m)^WantedBy=multi-user\.target\b")
        changes = [c for c in self.calls() if c.startswith("systemctl") and " is-" not in c]
        self.assertEqual(changes, ["systemctl daemon-reload", "systemctl enable proxcloud-gateway-nodes.service", "systemctl restart proxcloud-gateway-nodes.service"])
        for copy in (False, True):  # the copy on the node does the same, and writes itself again
            done = self.run_it("install", copy=copy)
            self.assertEqual(done.returncode, 0, done.stdout + done.stderr)
            self.assertEqual(self.written(), first)
        self.assertNotIn("flush", " ".join(self.calls()))

    def test_check_names_each_problem(self):
        self.assertEqual(self.run_it("install").returncode, 0)
        cases = {
            "a missing table": (None, "the table proxcloud_xfw is not loaded"),
            "a missing chain": (LOADED[:LOADED.index("\tchain output")] + "}\n", "chain output is missing"),
            "another priority": (LOADED.replace("-320", "-300"), "chain zone is"),
            "a rule for every bridge": (LOADED.replace('meta ibrname "xfw*" counter drop', "counter drop"), "chain input is"),
            "a rule for other bridges": (LOADED.replace('obrname "xfw*"', 'obrname "vmbr*"'), "chain output is"),
            "a zone on every frame": (LOADED.replace(" meta protocol { ip, ip6 }", ""), "chain zone is"),
            "a rule before the drop": (LOADED.replace("\t\tmeta obrname", "\t\taccept\n\t\tmeta obrname"), "chain output is"),
            "a table that is switched off": (LOADED.replace("{\n", "{\n\tflags dormant\n\n", 1), "flags dormant"),
        }
        for name, (loaded, problem) in cases.items():
            with self.subTest(name):
                (self.root / "loaded").unlink(missing_ok=True)
                if loaded:
                    self.assertNotEqual(loaded, LOADED)
                    (self.root / "loaded").write_text(loaded)
                done = self.run_it("check", copy=True)
                first, *problems = done.stdout.splitlines()
                self.assertEqual((done.returncode, first), (1, "pve1: NOT READY, run install on this node"), done.stderr)
                self.assertEqual(len(problems), 1, problems)
                self.assertIn(problem, problems[0])
        (self.root / "loaded").write_text(LOADED)
        for state, bad in (("is-active", "inactive"), ("is-active", "failed"), ("is-enabled", "disabled")):
            with self.subTest(state=bad):
                good = (self.root / state).read_text()
                (self.root / state).write_text(bad + "\n")
                done = self.run_it("check")
                self.assertEqual(done.returncode, 1)
                self.assertIn(bad, done.stdout.splitlines()[1])
                (self.root / state).write_text(good)
        self.assertEqual(self.run_it("check").returncode, 0)

    def test_rules_that_nft_refuses_change_nothing(self):
        (self.root / "refuse").touch()
        done = self.run_it("install")
        self.assertEqual(done.returncode, 1)
        self.assertIn("Nothing was changed", done.stderr)
        self.assertEqual(self.written(), {})
        self.assertEqual([c for c in self.calls() if c.startswith("systemctl")], [])

    def test_install_keeps_what_it_did_not_write(self):
        foreign = "# the operator's own\n"
        other = LOADED.replace("\tchain zone", "\tchain mine {\n\t\tip saddr 192.0.2.1 accept\n\t}\n\n\tchain zone", 1)
        for path in (self.rules, self.unit, self.copy, None):
            with self.subTest(path=path and path.name):
                if path:
                    path.parent.mkdir(parents=True, exist_ok=True)
                    path.write_text(foreign)
                else:
                    (self.root / "loaded").write_text(other)
                before = self.written()
                done = self.run_it("install")
                self.assertEqual(done.returncode, 1, done.stdout)
                self.assertIn(str(path) if path else "table bridge proxcloud_xfw exists", done.stderr)
                self.assertIn("Nothing was changed", done.stderr)
                self.assertEqual(self.written(), before)
                self.assertEqual([c for c in self.calls() if c.startswith("systemctl")], [])
                if path:
                    path.unlink()
        self.assertEqual((self.root / "loaded").read_text(), other)
        self.unit.symlink_to("/dev/null")  # masked by the operator
        self.assertIn(str(self.unit), self.run_it("install").stderr)
        self.unit.unlink()
        # Our table without our files, then our files beside our table that was changed: both are ours to repair.
        accept = LOADED.replace("\t\tmeta obrname", "\t\taccept\n\t\tmeta obrname")
        for loaded in (LOADED, LOADED, accept, LOADED.replace("-320", "-300"), LOADED[:LOADED.index("\tchain output")] + "}\n",
                       LOADED.replace("{\n", "{\n\tflags dormant\n\n", 1), None):
            (self.root / "loaded").unlink(missing_ok=True)
            if loaded:
                (self.root / "loaded").write_text(loaded)
            done = self.run_it("install")
            self.assertEqual(done.returncode, 0, done.stdout + done.stderr)
            self.assertEqual((self.root / "loaded").read_text(), LOADED)
        # Our files do not make another table ours.
        before = self.written()
        head, hook = "table bridge proxcloud_xfw {\n", "\t\ttype filter hook input priority 0; policy accept;\n"
        for loaded in (other, f"{head}\tchain local_policy {{\n{hook}\t}}\n}}\n", f"{head}\tchain input {{\n{hook}\t\tip saddr 192.0.2.1 drop\n\t}}\n}}\n",
                       LOADED.replace("\tchain zone", "\tset mine {\n\t\ttype ipv4_addr\n\t}\n\n\tchain zone", 1), f"{head}}}\n"):
            for copy in (False, True):
                with self.subTest(loaded=loaded, copy=copy):
                    (self.root / "loaded").write_text(loaded)
                    (self.root / "calls").unlink()
                    done = self.run_it("install", copy=copy)
                    self.assertEqual(done.returncode, 1, done.stdout)
                    self.assertIn("Nothing was changed", done.stderr)
                    self.assertEqual(((self.root / "loaded").read_text(), self.written()), (loaded, before))
                    self.assertEqual([c for c in self.calls() if c.startswith("systemctl")], [])

    def test_install_refuses_elsewhere(self):
        for env, said in (({"FAKE_UID": "1000"}, "root"), ({}, "not a Proxmox node")):
            if not env:
                (self.root / "etc/pve").rmdir()
            done = self.run_it("install", **env)
            self.assertEqual(done.returncode, 1)
            self.assertIn(said, done.stderr)
        for args in ((), ("remove",)):
            self.assertEqual(self.run_it(*args).returncode, 2)
        self.assertEqual((self.written(), self.calls()), ({}, []))

    def test_install_needs_nft(self):
        (self.root / "bin/nft").unlink()
        for tool in ("bash", "sed", "cat"):  # a PATH without the nft of this machine
            (self.root / "bin" / tool).symlink_to(subprocess.run(["which", tool], capture_output=True, text=True, check=True).stdout.strip())
        done = self.run_it("install", PATH=f"{self.root}/bin")
        self.assertEqual(done.returncode, 1)
        self.assertIn("nft is missing", done.stderr)
        self.assertEqual(self.written(), {})


class RemovalCheckTests(unittest.TestCase):
    def test_the_documented_command_says_none_left_only_after_a_good_read(self):
        section = (INSTALLER.parent / "docs/cloud-integration.md").read_text().split("**Remove the rules**", 1)[1]
        command = section.split("```sh\n", 1)[1].split("```", 1)[0]
        none = "No network with its own gateway is left."
        for name, answer, code, want in (
            ("none at all", "[]", 0, none),
            ("only others", '[{"vnet":"vabc12","alias":"xfw"}]', 0, none),
            ("one left", '[{"vnet":"vabc12"},{"vnet":"xfwab12c"}]', 0, "STOP, still there: xfwab12c"),
            ("a deletion not applied", '[{"vnet":"xfwab12c","state":"deleted"}]', 0, "STOP, still there: xfwab12c"),
            ("a failed read", "", 2, ""),
            ("a failed read with an answer", "[]", 2, ""),
            ("no answer", "", 0, ""),
            ("half an answer", '[{"vnet":"vabc12"', 0, ""),
            ("another answer", '[{"zone":"overlay"}]', 0, ""),
            ("an object", "{}", 0, ""),
            ("a text", '""', 0, ""),
            ("null", "null", 0, ""),
            ("a list of texts", '["xfwab12c"]', 0, ""),
            ("no name", '[{"vnet":""}]', 0, ""),
            ("a name that is no text", '[{"vnet":["xfwab12c"]}]', 0, ""),
        ):
            with self.subTest(name), tempfile.TemporaryDirectory() as tmp:
                pvesh = Path(tmp) / "pvesh"
                # Without --pending 1 Proxmox leaves out what waits for its deletion.
                pvesh.write_text(f"""#!/bin/sh
[ "$*" = "get /cluster/sdn/vnets --pending 1 --output-format json" ] || exit 9
echo '{answer}'
exit {code}
""")
                pvesh.chmod(0o755)
                done = subprocess.run(["bash", "-c", command], capture_output=True, text=True, timeout=30, env={"PATH": f"{tmp}:{os.environ['PATH']}"})
                self.assertEqual(done.stdout.strip(), want, done.stderr)
                self.assertEqual(done.returncode == 0, want != "", done.stderr)


class AddNodeTests(unittest.TestCase):
    def test_a_new_node_is_reminded_only_with_the_switch_on(self):
        plays = yaml.safe_load((INSTALLER / "playbooks/70-add-node.yml").read_text())
        tasks = next(p for p in plays if p.get("name") == "Tell the portal")["tasks"]
        reminder = next(t for t in tasks if "proxcloud-gateway-nodes.sh" in str(t))
        rows = {"on": {"network": {"customerGateway": True}}, "off": {"network": {}}, "bare": {}, "null": {"network": None}}
        play = [{"hosts": "localhost", "connection": "local", "gather_facts": False, "tasks": [
            {"ansible.builtin.include_tasks": "task.yml", "vars": {"pc": {"provider": {"name": name}}}} for name in [*rows, "unknown"]]}]
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "task.yml").write_text(yaml.safe_dump([reminder]))
            (root / "play.yml").write_text(yaml.safe_dump(play))
            data = {"pc_node": "pve4", "pc_services": {"json": {"data": [{"name": n, "config": c} for n, c in rows.items()]}}}
            (root / "vars.yml").write_text(yaml.safe_dump(data))
            done = subprocess.run([str(Path(sys.executable).parent / "ansible-playbook"), "-i", "localhost,", root / "play.yml", "-e", f"@{root}/vars.yml"],
                                  capture_output=True, text=True, timeout=60, env={**os.environ, "ANSIBLE_CONFIG": str(INSTALLER / "ansible.cfg")})
        self.assertEqual(done.returncode, 0, done.stdout + done.stderr)
        command = 'ssh root@pve4 "bash -s install" < installer/playbooks/files/proxcloud-gateway-nodes.sh'
        self.assertEqual([line.strip(" -") for line in done.stdout.splitlines()].count(command), 1, done.stdout)  # on one line, to copy


if __name__ == "__main__":
    unittest.main()
