#!/usr/bin/env python3
"""Offline check of the programs the stages download, and of the hosts they reach: a k3s that did not arrive or does not run
yet stops stage 30 before the next server, a download that was cut short leaves no program behind, and a run without stage 25
finds the management VMs of mgmt.placement=pve-vm. No cluster, no network.

Run with the installer venv: python installer/tests/test_programs.py
"""
import configparser
import hashlib
import io
import json
import os
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest
import zipfile
from pathlib import Path

import yaml
from ansible.parsing.dataloader import DataLoader
from ansible.plugins.loader import init_plugin_loader
from ansible.template import Templar

INSTALLER = Path(__file__).resolve().parent.parent
PLAYBOOKS = INSTALLER / "playbooks"
init_plugin_loader()
NEW, OLD = "v1.35.12+k3s1", "v1.35.10+k3s1"


def play(stage):
    return DataLoader().load_from_file(str(PLAYBOOKS / stage))[0]


def script(path, body):
    path.write_text("#!/bin/sh\n" + body)
    path.chmod(0o755)


def sha256(data):
    return hashlib.sha256(data).hexdigest()


class K3sTests(unittest.TestCase):
    def setUp(self):
        self.play = play("30-mgmt-cluster.yml")
        self.tasks = {t["name"]: t for t in self.play["tasks"]}

    def install(self, curl, script_sha256=sha256(b'echo "$INSTALL_K3S_VERSION $*" > "$OUT"\n')):
        """(exit code, what the installed script wrote) of the install task, with this body as curl."""
        with tempfile.TemporaryDirectory() as d:
            script(Path(d, "curl"), curl)
            variables = {"pc_ver": {"k3s": NEW, "k3s_install_sha256": script_sha256}, "inventory_hostname": "a"}
            shell = Templar(loader=DataLoader(), variables=variables).template(self.tasks["Install or upgrade k3s"]["ansible.builtin.shell"])
            self.assertIn("/var/lib/rancher/", shell)  # the machine that runs this test keeps its own
            env = dict(os.environ, PATH=d + ":" + os.environ["PATH"], OUT=d + "/out", TMPDIR=d)
            code = subprocess.run(["/bin/sh", "-c", shell.replace("/var/lib/rancher/", d + "/rancher/")], env=env, capture_output=True).returncode
            self.assertEqual([p.name for p in Path(d).iterdir() if p.name not in ("curl", "out", "rancher")], [])  # nothing left behind
            return code, Path(d, "out").read_text() if Path(d, "out").exists() else ""

    def test_postgresql_can_signal_on_ubuntu_2604(self):
        names = list(self.tasks)
        task = "Let the processes of one container signal each other"
        self.assertLess(names.index(task), names.index("Install or upgrade k3s"))  # a running container keeps its label
        line = "kernel.apparmor_restrict_unprivileged_unconfined = 0\n"
        # Value now, drop-in before: what the step says, and whether the value lasts over a boot.
        for before, saved, out in (("1\n", "", "changed\n"), ("0\n", "", "changed\n"), ("0\n", line, ""), ("1\n", line, "changed\n"), (None, "", "")):
            with tempfile.TemporaryDirectory() as d:
                value, conf = Path(d, "value"), Path(d, "stack.conf")
                if before is not None:
                    value.write_text(before)
                if saved:
                    conf.write_text(saved)
                run = self.signal_step(task, value, conf)
                self.assertEqual((run.returncode, run.stdout, run.stderr), (0, out, ""))
                self.assertEqual(conf.exists(), before is not None)
                if before is not None:
                    self.assertIn(line, conf.read_text())
                    self.assertEqual(value.read_text().strip(), "0")
        # A kernel setting that cannot be written stops the stage and leaves no file behind.
        with tempfile.TemporaryDirectory() as d:
            conf = Path(d, "stack.conf")
            run = self.signal_step(task, Path("/proc/version"), conf)
            self.assertEqual((run.returncode, run.stdout, conf.exists()), (1, "", False))
            self.assertIn("does not let the installer write", run.stderr)

    def test_chrony_steps_at_any_time_and_takes_the_named_servers(self):
        task = self.tasks["Let chrony correct the clock at any time"]
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            conf, own, restarts = d / "chrony.conf", d / "proxcloud.conf", d / "restarts"
            script(d / "systemctl", '[ "$1" = is-active ] || echo "$@" >> ' + str(restarts))

            def run(servers):
                play = [{"hosts": "localhost", "gather_facts": False, "tasks": [
                    dict(task, **{"ansible.builtin.shell": task["ansible.builtin.shell"].replace("/etc/chrony", tmp)}),
                    {"ansible.builtin.debug": {"msg": "CHANGED={{ pc_chrony_set.changed }}"}}]}]
                (d / "play.yml").write_text(json.dumps(play))  # JSON is YAML; yaml cannot dump what the loader read
                done = subprocess.run([str(Path(sys.executable).with_name("ansible-playbook")), "-i", "localhost,", "-c", "local",
                                       "-e", json.dumps({"pc": {"mgmt": {"ntp_servers": servers}}}), str(d / "play.yml")],
                                      capture_output=True, text=True, env=dict(os.environ, PATH=tmp + ":" + os.environ["PATH"]))
                self.assertEqual(done.returncode, 0, done.stdout + done.stderr)
                return "CHANGED=True" in done.stdout

            self.assertFalse(run([]))  # a server that runs another time daemon keeps it
            self.assertFalse(own.exists())
            conf.write_text("makestep 1 3\n")
            self.assertTrue(run(["192.0.2.1", "time.example.com"]))
            self.assertEqual(own.read_text().splitlines()[1:],
                             ["makestep 1 -1",
                              "# Beside NTS sources (Ubuntu 26.04) chrony's default never selects a server without authentication.",
                              "authselectmode ignore", "server 192.0.2.1 iburst", "server time.example.com iburst"])
            # After chrony's own makestep: the last one counts.
            self.assertEqual(conf.read_text(), "makestep 1 3\n\ninclude %s\n" % own)
            self.assertFalse(run(["192.0.2.1", "time.example.com"]))
            self.assertTrue(run([]))
            self.assertEqual(own.read_text().splitlines()[1:], ["makestep 1 -1"])
            self.assertEqual(restarts.read_text().splitlines(), ["restart chrony"] * 2)

    def signal_step(self, task, value, conf):
        shell = self.tasks[task]["ansible.builtin.shell"]
        shell = shell.replace("/proc/sys/kernel/apparmor_restrict_unprivileged_unconfined", str(value))
        shell = shell.replace("/etc/sysctl.d/90-proxcloud-apparmor-stack.conf", str(conf))
        self.assertNotIn("/etc/", shell)  # the machine that runs this test keeps its own
        return subprocess.run(["/bin/sh", "-c", shell], capture_output=True, text=True)

    def test_a_failed_download_fails_the_stage(self):
        self.assertEqual(self.install("exit 22\n"), (22, ""))
        # Half a script with a failure is not run either.
        half = 'while [ "$1" != -o ]; do shift; done\necho \'echo ran > "$OUT"\' > "$2"\n'
        self.assertEqual(self.install(half + "exit 18\n"), (18, ""))

    def test_the_script_gets_only_the_version_and_the_server_command(self):
        fetch = 'while [ "$1" != -o ]; do shift; done\necho \'echo "$INSTALL_K3S_VERSION $*" > "$OUT"\' > "$2"\n'
        self.assertEqual(self.install(fetch), (0, NEW + " server\n"))
        # The script of that version, and only the pinned one: another is not run.
        self.assertEqual(self.install('[ "$4" = https://raw.githubusercontent.com/k3s-io/k3s/v1.35.12%2Bk3s1/install.sh ] || exit 3\n' + fetch)[0], 0)
        self.assertEqual(self.install(fetch, script_sha256="0" * 64), (1, ""))

    def test_an_old_server_that_is_ready_does_not_pass(self):
        self.assertEqual(self.play["serial"], 1)
        names = list(self.tasks)
        wait = "Wait until this server runs the pinned k3s"
        self.assertLess(names.index("Install or upgrade k3s"), names.index(wait))
        task = self.tasks[wait]
        self.assertEqual(task["when"], "not ansible_check_mode")
        self.assertNotIn("ignore_errors", task)

        def passes(rc, stdout):
            variables = {"pc_ver": {"k3s": NEW}, "pc_k3s_runs": {"rc": rc, "failed": rc != 0, "stdout": stdout}}
            return Templar(loader=DataLoader(), variables=variables).template("{{ %s }}" % task["until"])
        self.assertTrue(passes(0, json.dumps({"gitVersion": NEW})))
        self.assertFalse(passes(0, json.dumps({"gitVersion": OLD})))
        self.assertFalse(passes(1, ""))

    def test_a_failure_stops_the_stage_and_does_not_print_the_join_token(self):
        config = DataLoader().load_from_file(str(PLAYBOOKS / "tasks/k3s-config.yml"))
        token = [t for t in config + next(t['block'] for t in config if 'block' in t) if 'pc_k3s_token_raw' in str(t) and 'block' not in t]
        self.assertEqual(len(token), 2)
        for task in token:
            self.assertIs(task.get("no_log"), True, task["name"])
        names = list(self.tasks)
        self.assertEqual(names.index("Stop when k3s was not installed"), names.index("Install or upgrade k3s") + 1)
        stop = self.tasks["Stop when k3s was not installed"]
        self.assertNotIn("ignore_errors", stop)
        for result, passes in (({"rc": 0}, True), ({"rc": 22}, False), ({"msg": "no rc"}, False)):
            variables = {"pc_ver": {"k3s": NEW}, "inventory_hostname": "mgmt2", "pc_k3s_install": {**result, "cmd": "--token SECRET"}}
            templar = Templar(loader=DataLoader(), variables=variables)
            self.assertIs(templar.template("{{ %s }}" % stop["ansible.builtin.assert"]["that"]), passes, result)
            said = templar.template(stop["ansible.builtin.assert"]["fail_msg"])
            self.assertIn("mgmt2: exit status %s" % result.get("rc", "unknown"), said)
            self.assertNotIn("SECRET", said)


class ProgramTests(unittest.TestCase):
    """Every program that a stage puts into /usr/local/bin once: the file is the sign that it is there."""

    def test_a_download_that_was_cut_short_is_made_again(self):
        whole = os.urandom(1 << 20)
        tgz, archive = io.BytesIO(), io.BytesIO()
        with tarfile.open(fileobj=tgz, mode="w:gz") as tar:
            info = tarfile.TarInfo("linux-amd64/helm")
            info.size = len(whole)
            tar.addfile(info, io.BytesIO(whole))
        with zipfile.ZipFile(archive, "w") as z:
            z.writestr("packer", whole)
        downloads = {"helm": tgz.getvalue(), "packer": archive.getvalue(), "clusterctl": whole}
        shell, = DataLoader().load_from_file(str(PLAYBOOKS / "tasks/program.yml"))
        seen = []
        for stage in sorted(PLAYBOOKS.glob("*.yml")):
            for p in DataLoader().load_from_file(str(stage)):
                for task in p.get("tasks", []):
                    # No stage has a way of its own to put a program there.
                    self.assertNotRegex(str(task.get("ansible.builtin.shell", "")), r"(-o|-C|-d) /usr/local/bin.*(helm|packer|clusterctl)", stage.name)
                    if task.get("ansible.builtin.include_tasks") != "tasks/program.yml":
                        continue
                    name = task["vars"]["program"]
                    seen.append((stage.name, name))
                    with self.subTest(stage=stage.name, program=name), tempfile.TemporaryDirectory() as d:
                        d = Path(d)
                        (d / "bin").mkdir()
                        (d / "fake").mkdir()
                        (d / "archive").write_bytes(downloads[name])
                        (d / "cut").touch()
                        script(d / "fake/curl", 'out=/dev/stdout\nwhile [ $# -gt 0 ]; do [ "$1" != -o ] || out=$2; shift; done\n'
                                                '[ ! -e "$D/cut" ] || { head -c 500000 "$D/archive" > "$out"; exit 18; }\ncat "$D/archive" > "$out"\n')
                        script(d / "fake/unzip", '[ "$1 $3" = "-q packer" ] && exec python3 -m zipfile -e "$2" .\n')
                        pins = {"helm": "v1", "packer": "1", "capi": "v1", **{n + "_sha256": sha256(b) for n, b in downloads.items()}}
                        variables = {"pc_ver": pins, **task["vars"]}
                        templar = Templar(loader=DataLoader(), variables=variables)
                        self.assertEqual(templar.template(shell["args"]["creates"]), "/usr/local/bin/" + name)
                        run = templar.template(shell["ansible.builtin.shell"]).replace("/usr/local/bin/", str(d / "bin") + "/")
                        env = dict(os.environ, PATH=str(d / "fake") + ":" + os.environ["PATH"], D=str(d))
                        self.assertNotEqual(subprocess.run(["/bin/sh", "-c", run], env=env, capture_output=True).returncode, 0)
                        self.assertEqual(list((d / "bin").iterdir()), [])  # so the next run does it again
                        (d / "cut").unlink()
                        pins[name + "_sha256"] = "0" * 64  # another file than the pinned one
                        other = templar.template(shell["ansible.builtin.shell"]).replace("/usr/local/bin/", str(d / "bin") + "/")
                        self.assertNotEqual(subprocess.run(["/bin/sh", "-c", other], env=env, capture_output=True).returncode, 0)
                        self.assertEqual(list((d / "bin").iterdir()), [])
                        again = subprocess.run(["/bin/sh", "-c", run], env=env, capture_output=True, text=True)
                        self.assertEqual(again.returncode, 0, again.stderr)
                        self.assertEqual([p.name for p in (d / "bin").iterdir()], [name])
                        self.assertEqual((d / "bin" / name).read_bytes(), whole)
                        self.assertTrue(os.access(d / "bin" / name, os.X_OK))
        self.assertEqual(seen, [("20-templates.yml", "packer"), ("35-local-images.yml", "helm"),
                                ("50-services-cluster.yml", "clusterctl"), ("50-services-cluster.yml", "helm")])


    def test_the_barman_manifest_is_the_pinned_one(self):
        text = (PLAYBOOKS / "files/services-platform.sh").read_text()
        step = text[text.index("barman=$(mktemp)"):text.index("\nlog registry and charts")]
        for pin, applied in ((sha256(b"manifest\n"), "apply --server-side -f"), ("0" * 64, "")):
            with tempfile.TemporaryDirectory() as d:
                script(Path(d, "curl"), 'while [ "$1" != -o ]; do shift; done\necho manifest > "$2"\n')
                script(Path(d, "kubectl"), 'echo "$*" >> "$OUT"\n')
                env = dict(os.environ, PATH=d + ":" + os.environ["PATH"], OUT=d + "/out", TMPDIR=d, BARMAN_PLUGIN_VERSION="v1", BARMAN_PLUGIN_SHA256=pin)
                run = subprocess.run(["bash", "-c", "set -euo pipefail\n" + step], env=env, capture_output=True)
                self.assertEqual(run.returncode == 0, bool(applied))
                self.assertIn(applied, Path(d, "out").read_text() if applied else "")
                self.assertEqual(Path(d, "out").exists(), bool(applied))


class ManagementHostTests(unittest.TestCase):
    """The example inventory says to leave the group mgmt empty with placement=pve-vm: only stage 25 filled it, for its own run."""

    def reached(self, hosts, *books, args=(), **mgmt):
        """(exit code, output, the hosts of the group mgmt that a later play of the same run works on) with the example site."""
        with tempfile.TemporaryDirectory() as d:
            site = Path(d, "site")
            shutil.copytree(INSTALLER / "inventory/example", site)
            (site / "hosts.yml").write_text(yaml.safe_dump({"all": {"children": {"mgmt": {"hosts": hosts}}}}))
            settings = site / "group_vars/all/proxcloud.yml"
            values = yaml.safe_load(settings.read_text())
            values["proxcloud"]["mgmt"] = mgmt
            settings.write_text(yaml.safe_dump(values))
            Path(d, "stage.yml").write_text(yaml.safe_dump([{"hosts": "mgmt", "gather_facts": False, "tasks": [
                {"ansible.builtin.debug": {"msg": "REACHED {{ inventory_hostname }} {{ ansible_user }}@{{ ansible_host }}"}}]}]))
            done = subprocess.run([str(Path(sys.executable).parent / "ansible-playbook"), "-i", str(site / "hosts.yml"), "-e", "pc_site_dir=%s" % site,
                                   *args, *(str(PLAYBOOKS / b) for b in books), d + "/stage.yml"], cwd=INSTALLER, capture_output=True, text=True,
                                  env={**os.environ, "ANSIBLE_CONFIG": str(INSTALLER / "ansible.cfg")})
            # Ansible asks the hosts side by side: they answer in any order.
            return done.returncode, done.stdout + done.stderr, sorted(re.findall(r"REACHED (\S+ \S+)", done.stdout))

    def test_a_run_without_stage_25_finds_the_vms(self):
        vm = {"servers": 3, "ips": ["192.0.2.30/24", "192.0.2.31/24", "192.0.2.32/24"], "gateway": "192.0.2.1", "user": "debian"}
        code, out, hosts = self.reached({}, "mgmt-hosts.yml", placement="pve-vm", vm=vm)
        self.assertEqual((code, hosts), (0, ["pc-mgmt-1 debian@192.0.2.30", "pc-mgmt-2 debian@192.0.2.31", "pc-mgmt-3 debian@192.0.2.32"]), out)
        # The control, and the fault: without it every play of the management hosts is skipped, and that is a success.
        self.assertEqual(self.reached({}, placement="pve-vm", vm=vm)[::2], (0, []))
        # A site that lists its hosts keeps its list: a VM under a second name would join itself.
        own = {"mine": {"ansible_host": "192.0.2.30", "ansible_user": "ops"}}
        code, out, hosts = self.reached(own, "mgmt-hosts.yml", placement="pve-vm", vm={**vm, "servers": 1})
        self.assertEqual((code, hosts), (0, ["mine ops@192.0.2.30"]), out)

    def test_a_dry_run_gets_past_stage_30(self):
        here = {"here": {"ansible_connection": "local", "ansible_become": False, "ansible_host": "192.0.2.30", "ansible_user": "ops"}}
        code, out, hosts = self.reached(here, "mgmt-probe.yml", "30-mgmt-cluster.yml", args=["--check"], placement="ssh")
        self.assertEqual((code, hosts), (0, ["here ops@192.0.2.30"]), out)

    def test_a_run_without_a_management_host_is_refused(self):
        for mgmt in ({"placement": "ssh"}, {"placement": "pve-vm", "vm": {"servers": 1, "ips": []}}):
            code, out, hosts = self.reached({}, "mgmt-hosts.yml", **mgmt)
            self.assertNotEqual(code, 0, out)
            self.assertIn("No management host", out)
            self.assertEqual(hosts, [])

    def test_every_command_looks_for_them_first(self):
        def plays(book):
            for p in yaml.safe_load((PLAYBOOKS / book).read_text()):
                if "import_playbook" in p:
                    yield from plays(p["import_playbook"])
                else:
                    yield book, p["hosts"]
        checked = set()
        for target, books in re.findall(r"^([\w-]+): deps *;(.*)$", (INSTALLER / "Makefile").read_text(), re.M):
            known = False
            for book, hosts in (x for b in re.findall(r"playbooks/([\w-]+\.yml)", books) for x in plays(b)):
                if book in ("mgmt-hosts.yml", "25-mgmt-vms.yml"):
                    known = True
                elif (hosts.startswith("mgmt") or "pc_mgmt_target" in hosts) and book not in ("00-preflight.yml", "mgmt-probe.yml"):
                    checked.add(target)
                    self.assertTrue(known, "make %s: %s" % (target, book))
        self.assertEqual(checked, {"install", "templates", "upgrade", "services", "add-node", "mgmt-scale", "backup-key", "gateway-move"})


class JournalTests(unittest.TestCase):
    def test_modules_do_not_write_their_arguments_to_the_journal(self):
        """`uri` does not hide its headers, and they carry the Proxmox token, the Keycloak token and API keys."""
        config = configparser.ConfigParser()
        config.read(INSTALLER / "ansible.cfg")
        self.assertTrue(config.getboolean("defaults", "no_target_syslog", fallback=False))
        self.assertIn("ANSIBLE_CONFIG=$(CURDIR)/ansible.cfg", (INSTALLER / "Makefile").read_text())


if __name__ == "__main__":
    unittest.main()
