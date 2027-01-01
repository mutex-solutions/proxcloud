#!/usr/bin/env python3
"""The version stage 35 stamps into the API image it builds, rendered from the real variables in throwaway repositories, what
stage 40 says about the update check, which only published images have a key for, which sites it asks about RabbitMQ,
whose yes stage 20 wants before it builds an OS template with the NVIDIA driver inside, which certificate of Proxmox the image pipeline trusts, and which template stages 45 and 56 clone.

Run with the installer venv: python installer/tests/test_local_images.py
"""
import hashlib
import json
import os
from pathlib import Path
import re
import socketserver
import ssl
import subprocess
import tempfile
import threading
import unittest

from ansible.parsing.dataloader import DataLoader
from ansible.plugins.loader import filter_loader, init_plugin_loader
from ansible.template import Templar
import yaml

PLAYBOOKS = Path(__file__).resolve().parents[1] / "playbooks"
init_plugin_loader()
filter_loader.add_directory(str(PLAYBOOKS.parent / "filter_plugins"))
# The loader marks the strings as templates we trust, as a play does.
COMPUTED = DataLoader().load_from_file(str(PLAYBOOKS / "group_vars/all/computed.yml"))
BUILDS = DataLoader().load_from_file(str(PLAYBOOKS / "35-local-images.yml"))[1]["vars"]["builds"]


def render(root):
    """(revision, tag, builds) of a checkout at root."""
    variables = {"pc_repo_root": str(root), **{k: COMPUTED[k] for k in ("pc_build_revision", "pc_build_tag")}}
    templar = Templar(loader=DataLoader(), variables=variables)
    return tuple(templar.template(v) for v in (COMPUTED["pc_build_revision"], COMPUTED["pc_build_tag"], BUILDS))


class LocalRegistryTests(unittest.TestCase):
    def test_the_image_is_named_by_digest(self):
        docs = (PLAYBOOKS / "templates/registry.yml.j2").read_text()
        self.assertRegex(docs, r"image: docker\.io/library/registry:[\d.]+@sha256:[0-9a-f]{64}\s")

    def test_a_push_that_ended_before_the_chart_is_made_again(self):
        registry, _, push = yaml.safe_load((PLAYBOOKS / "35-local-images.yml").read_text())
        look = next(t for t in registry["tasks"] if t["name"] == "Is this tag pushed already")["ansible.builtin.uri"]["url"]
        self.assertEqual(look, "http://{{ pc_local_registry }}/v2/charts/proxcloud/manifests/{{ pc_chart_version }}")
        run = next(t for t in push["tasks"] if t["name"] == "Push the images and the chart")["ansible.builtin.shell"]
        self.assertTrue(run.startswith("set -eu\n"))
        self.assertLess(run.index("\ndone\n"), run.index("helm push "))  # last, so it proves that the images are there


class BrokerDecisionTests(unittest.TestCase):
    """Stage 40 wants the decision about RabbitMQ from a site that has or had one, and from no other."""

    def test_asked_only_where_a_broker_was(self):
        task = next(t for t in DataLoader().load_from_file(str(PLAYBOOKS / "40-mgmt-platform.yml"))[0]["tasks"]
                    if t["name"] == "Require an explicit and evidenced existing-site cutover decision")
        written = (PLAYBOOKS / "templates/app-proxcloud.yml.j2").read_text()

        def application(mode, **values):
            """As stage 40 writes it: the lines of the template that hold the decision."""
            lines = written[written.index("        jobsMigration:"):written.index("{% if pc.jobs_migration.mode == 'retain' %}")]
            no = dict.fromkeys(("evidence", "producers_stopped", "consumers_stopped", "drained_or_reconciled", "retention_prepared"), "")
            made = Templar(loader=DataLoader(), variables={"pc": {"jobs_migration": {**no, "mode": mode}}}).template(lines)
            return json.dumps({"spec": {"source": {"helm": {"valuesObject": {**yaml.safe_load(made), **values}}}}})

        def asked(app="", brokers=(), mode=""):
            variables = {"pc_migration_app": {"stdout": app} if app is not None else {"skipped": True},
                         "pc_legacy_brokers": list(brokers), "pc": {"jobs_migration": {"mode": mode}}}
            return Templar(loader=DataLoader(), variables=variables).template("{{ %s }}" % task["when"])
        self.assertFalse(asked(app=None))  # the first run
        self.assertFalse(asked())
        self.assertFalse(asked(app=application("")))  # every later run of a site that began without a broker
        self.assertTrue(asked(app=application(""), brokers=[{"metadata": {"name": "found"}}]))
        self.assertTrue(asked(app=application("cutover")))  # decided before: the inventory still has to say so
        self.assertTrue(asked(app=application("retain")))
        self.assertTrue(asked(app=application("", rabbitmqCluster={"enabled": True})))
        self.assertTrue(asked(app=application("", externalRabbitmq={"host": "mq"})))
        self.assertTrue(asked(app='{"spec": {"source": {"helm": {"valuesObject": {"rabbitmq": {"enabled": false}}}}}}'))  # before 0.4.0
        self.assertTrue(asked(app='{"spec": {"source": {}}}'))  # not made here
        self.assertTrue(asked(mode="cutover"))


class DriverLicenceTests(unittest.TestCase):
    """Stage 20 builds an image with the NVIDIA driver only for a site that said yes to NVIDIA's licence."""

    def test_asked_for_these_images_only_and_before_anything_is_built(self):
        where, build = DataLoader().load_from_file(str(PLAYBOOKS / "20-templates.yml"))
        ask = where["tasks"][0]["ansible.builtin.assert"]
        task = next(t for t in build["tasks"] if t["name"] == "Build a template")
        defaults = DataLoader().load_from_file(str(PLAYBOOKS / "group_vars/all/defaults.yml"))["pc_defaults"]["templates"]

        def stage(item="", **site):
            variables = {"pc": {"templates": {**defaults, **site}}, "item": [item, "pve1"], "force": False,
                         "lh": {"pc_template_storage": "s", "pc_import_storage": "i"}}
            return Templar(loader=DataLoader(), variables=variables)

        def goes_on(**site):
            return bool(stage(**site).template("{{ %s }}" % ask["that"]))

        def argv(item, **site):
            return stage(item, **site).template(task["ansible.builtin.command"]["argv"])
        both = ["debian-13", "ubuntu-2604-nvidia", "ubuntu-2404-nvidia"]
        self.assertTrue(goes_on())  # the installer's own list
        self.assertTrue(goes_on(os=["debian-13", "ubuntu-2604-desktop"]))
        self.assertTrue(goes_on(os=both, accept_nvidia_licence=True))
        for no in (False, "false", "true", "yes", None, 1):  # a YAML true and nothing else
            self.assertFalse(goes_on(os=both, accept_nvidia_licence=no), no)
        self.assertFalse(goes_on(os=both))
        said = " ".join(stage(os=both).template(ask["fail_msg"]).split())
        self.assertIn("NVIDIA's licence applies to you, who run this site: https://www.nvidia.com/en-us/drivers/nvidia-license/.", said)
        self.assertIn("To build ubuntu-2604-nvidia and ubuntu-2404-nvidia, set proxcloud.templates.accept_nvidia_licence: true.", said)
        for name in both:
            self.assertEqual("--accept-nvidia-licence" in argv(name, os=both, accept_nvidia_licence=True), name.endswith("-nvidia"), name)
            self.assertNotIn("--accept-nvidia-licence", argv(name, os=both))
        self.assertEqual(argv("debian-13")[-3:], ["--keep", "2", "--if-missing"])  # as before


class TemplateTrustTests(unittest.TestCase):
    """Stages 20 and 25 hand images/build.py the certificate that Proxmox is checked against."""

    def setUp(self):
        self.tasks = DataLoader().load_from_file(str(PLAYBOOKS / "tasks/pve-ca.yml"))
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)

    def test_the_pinned_certificate_and_no_other(self):
        cert, key = self.dir / "cert.pem", self.dir / "key.pem"
        subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "2", "-subj", "/CN=pve1",
                        "-keyout", str(key), "-out", str(cert)], check=True, capture_output=True)
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain(cert, key)
        server = socketserver.ThreadingTCPServer(("127.0.0.1", 0), socketserver.BaseRequestHandler)
        server.socket = context.wrap_socket(server.socket, server_side=True)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        task = next(t for t in self.tasks if t["name"] == "Read the pinned certificate")
        variables = {"pc": {"pve": {"api_url": "https://127.0.0.1:%d" % server.server_address[1]}}, "pc_gen": str(self.dir)}

        def read(pin):
            variables["pc_pve_uri"] = {"fingerprint": pin + "\n"}  # computed.yml
            shell = Templar(loader=DataLoader(), variables=variables).template(task["ansible.builtin.shell"])
            return subprocess.run(["/bin/bash", "-c", shell], capture_output=True, text=True)
        digest = hashlib.sha256(ssl.PEM_cert_to_DER_cert(cert.read_text())).hexdigest().upper()
        pin = ":".join(digest[i:i + 2] for i in range(0, 64, 2))
        self.assertEqual((read(pin).returncode, read(pin).stdout), (0, cert.read_text()))
        other = read("00" + pin[2:] if pin[:2] != "00" else "11" + pin[2:])
        self.assertEqual((other.returncode, other.stdout), (1, ""))

    def test_the_ca_of_the_site_else_the_pinned_certificate(self):
        write = self.tasks[-1]["ansible.builtin.copy"]
        for ca, expected in ((None, "PINNED\n"), ("CLUSTER CA\n", "CLUSTER CA\n")):
            variables = {"pc": {"pve": {"cluster_ca": ca}}, "pc_pve_cert": {"skipped": True} if ca else {"stdout": "PINNED"}}
            self.assertEqual(Templar(loader=DataLoader(), variables=variables).template(write["content"]), expected)

    def test_every_run_of_the_image_pipeline_gets_it(self):
        written, callers = self.tasks[-1]["ansible.builtin.copy"]["dest"], []
        for book in sorted(PLAYBOOKS.rglob("*.yml")):
            plays = yaml.safe_load(book.read_text())
            tasks = [t for p in plays if isinstance(p, dict) for t in p.get("tasks") or [p]] if isinstance(plays, list) else []
            for i, task in enumerate(tasks):
                if not re.search(r"build\.py'", json.dumps(task)):
                    continue
                callers.append(book.name)
                before = tasks[:i]
                self.assertIn("tasks/pve-ca.yml", [t.get("ansible.builtin.include_tasks") for t in before], book.name)
                files = [written] + [t["ansible.builtin.copy"]["dest"] for t in before if t.get("ansible.builtin.copy", {}).get("src") == written]
                self.assertEqual(task.get("environment", {}).get("PVE_CA_FILE"), files[-1], book.name)
        self.assertEqual(callers, ["20-templates.yml", "25-mgmt-vms.yml"])


class TemplateChoiceTests(unittest.TestCase):
    """Stages 45 and 56 clone the newest published template; one that was withdrawn by hand only where no other is."""

    def test_a_withdrawn_template_is_not_preferred(self):
        def row(vmid, *tags, node="pve1"):
            return {"vmid": vmid, "template": 1, "node": node, "tags": ";".join(tags)}
        for playbook, name in (("45-object-store.yml", "v"), ("56-sandbox-edge.yml", "e")):
            task = next(t for play in DataLoader().load_from_file(str(PLAYBOOKS / playbook)) for t in play.get("tasks", [])
                        if t["name"] == "Pick the template")
            (choice,) = task["ansible.builtin.set_fact"].values()

            def pick(*rows):
                variables = {"pc_vms": {"json": {"data": [{"vmid": 1, "node": "pve1"}, *rows]}}, "node": "pve1",
                             name: {"os": "debian-13"}, **task["vars"]}
                return int(Templar(loader=DataLoader(), variables=variables).template(choice))
            # Proxmox keeps tags in the order of the alphabet, unless the datacenter says otherwise.
            old = row(9201, "pc-img-debian-13", "pc-public", "pc-v-202611010000", "proxcloud")
            new = row(9202, "pc-img-debian-13", "pc-public", "pc-v-202612010000", "proxcloud")
            withdrawn = row(9203, "pc-img-debian-13", "pc-v-202610010000", "proxcloud")
            other = (row(9204, "pc-img-debian-13-desktop", "pc-public", "pc-v-202612020000", "proxcloud"),
                     row(9205, "pc-img-debian-13", "pc-public", "pc-v-202612020000", "proxcloud", node="pve2"))
            with self.subTest(playbook):
                self.assertEqual(pick(new, old, withdrawn, *other), 9202)
                self.assertEqual(pick(withdrawn, *other), 9203)  # as before: a stage that runs again does not stop here


class SandboxEntryBootTests(unittest.TestCase):
    """The sandbox entry is a load balancer appliance: its image carries HAProxy, and its first boot fetches no packages."""

    def test_no_package_upgrade_at_the_first_boot(self):
        task = next(t for play in DataLoader().load_from_file(str(PLAYBOOKS / "56-sandbox-edge.yml")) for t in play.get("tasks", [])
                    if t["name"] == "Create the VM")
        self.assertEqual(task["vars"]["vm"]["extra"]["ciupgrade"], 0)  # Proxmox's default is on.
        # clone-vm.yml sends `extra` with the rest of the configuration, before the first start, and only to a new VM.
        tasks = DataLoader().load_from_file(str(PLAYBOOKS / "tasks/clone-vm.yml"))
        names = [t["name"] for t in tasks]
        configure = tasks[names.index("Configure the VM")]
        self.assertLess(names.index("Configure the VM"), names.index("Start the VM"))
        self.assertEqual(configure["when"], "pc_vm_config.json.data.ciuser is not defined")
        post = next(t for t in configure["block"] if t["name"] == "Set the configuration")
        self.assertIn("combine(vm.extra | default({}))", post["pinned_uri"]["body"])

    def test_clone_does_not_configure_an_existing_vm_outside_its_pool(self):
        loader = DataLoader()
        tasks = loader.load_from_file(str(PLAYBOOKS / "tasks/clone-vm.yml"))
        names = [t["name"] for t in tasks]
        guard = names.index("Refuse a VM ID that another VM has")
        self.assertLess(guard, names.index("Configure the VM"))
        for vmid, allowed in ((41, False), (42, True)):
            variables = {"vm": {"name": "pc-entry", "node": "pve1", "vmid": 42},
                         "pc_vm_config": {"json": {"data": {"name": "pc-entry"}}},
                         "pc_vm_pool": {"json": {"data": {"members": [{"type": "qemu", "node": "pve1", "vmid": vmid}]}}}}
            templar = Templar(loader=loader, variables=variables)
            checks = tasks[guard]["ansible.builtin.assert"]["that"]
            self.assertEqual(all(templar.template("{{ %s }}" % check) for check in checks), allowed)

    def test_boot_disk_grows_before_cloud_init_marks_the_vm_configured(self):
        loader = DataLoader()
        tasks = loader.load_from_file(str(PLAYBOOKS / "tasks/clone-vm.yml"))
        block = next(t["block"] for t in tasks if t["name"] == "Configure the VM")
        names = [t["name"] for t in block]
        self.assertLess(names.index("Resize the boot disk"), names.index("Wait for the resize"))
        self.assertLess(names.index("Wait for the resize"), names.index("Set the configuration"))
        resize = block[names.index("Resize the boot disk")]
        for size, grows in (("5120M", True), ("60G", False), ("1T", False)):
            variables = {**resize["vars"], "vm": {"disk": 60},
                         "pc_vm_config": {"json": {"data": {"scsi0": f"store:vm-42-disk-0,size={size}"}}}}
            templar = Templar(loader=loader, variables=variables)
            self.assertEqual(templar.template("{{ %s }}" % resize["when"]), grows, size)


class UpdateCheckNoticeTests(unittest.TestCase):
    def test_said_once_before_the_first_start_and_only_where_the_portal_will_ask(self):
        tasks = DataLoader().load_from_file(str(PLAYBOOKS / "40-mgmt-platform.yml"))[0]["tasks"]
        names = [task["name"] for task in tasks]
        at = names.index("Say what the update check of a new installation does")
        self.assertLess(names.index("Read the existing platform Application"), at)
        self.assertLess(at, names.index("Apply the ProxCloud Application"))
        msg = tasks[at]["ansible.builtin.debug"]["msg"]

        def said(app="", build=False, check="on", version="v0.18.0"):
            """The message, or False where the task is skipped."""
            variables = {"pc_migration_app": {"stdout": app} if app is not None else {"skipped": True},
                         "pc": {"images": {"build": build}, "update_check": check}, "pc_ver": {"proxcloud": version}}
            templar = Templar(loader=DataLoader(), variables=variables)
            when = (templar.template("{{ %s }}" % condition) for condition in tasks[at]["when"])
            return all(when) and templar.template(msg)
        self.assertNotIn("\n", said().strip())  # one line
        for part in ("when it first starts and then once a day", "counts installations", 'update_check: "off"'):
            self.assertIn(part, said())
        # What internal/updatecheck/updatecheck.go sends: one GET, the query field method, and headers (headers()).
        for part in ("one GET request to https://updates.mutex.solutions/v1/proxcloud/check?method=helm,",
                     "whose only query field is method",
                     "X-Client-Session, X-Client-Version, X-Request-Time, X-Request-Id, X-Request-Token, User-Agent and Accept",
                     "https://github.com/mutex-solutions/proxcloud/blob/v0.18.0/docs/update-check.md"):
            self.assertIn(part, said())
        self.assertIn("blob/v0.17.1/docs/update-check.md", said(version="v0.17.1"))
        self.assertIn("when it first starts and", said(version="v0.18.0-rc.1"))
        self.assertIn("24 hours after its first start and", said(version="v0.17.1"))
        for version in ("v0.17.0", "v0.9.0", "dev-f6a9a11", "0.0.0-dev"):  # no key
            self.assertFalse(said(version=version), version)
        self.assertTrue(said(app=None))  # no ArgoCD yet: the read was skipped
        self.assertTrue(said(check=True))  # a bare on is a YAML boolean
        self.assertFalse(said(app='{"kind": "Application"}'))
        self.assertFalse(said(build=True))
        for check in ("off", False, "log", "nonsense"):
            self.assertFalse(said(check=check), check)


class RevisionTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name) / "a checkout"
        (self.root / "internal").mkdir(parents=True)
        (self.root / "internal/a.go").write_text("package a\n")

    def git(self, *args):
        env = {**os.environ, "GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_SYSTEM": os.devnull}
        return subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@example.test", *args], cwd=self.root,
                              env=env, check=True, capture_output=True, text=True).stdout.strip()

    def commit(self):
        self.git("init", "-q")
        self.git("add", ".")
        self.git("commit", "-qm", "one")
        return self.git("rev-parse", "HEAD")

    def test_the_release_tag_else_the_commit(self):
        sha = self.commit()
        self.git("tag", "charts-mirror-v5")
        self.git("tag", "v0.17.0-beta")
        revision, untagged, builds = render(self.root)
        self.assertEqual(revision, sha)
        self.assertRegex(untagged, r"^dev-%s[0-9a-f]*-[0-9a-f]{8}$" % sha[:7])
        # Only the API image gets it: the consoles' files are public.
        self.assertEqual({b["name"]: [a for a in b["args"] if "REVISION" in a] for b in builds},
                         {"proxcloud-api": ["REVISION=" + sha], "proxcloud-web": [], "proxcloud-admin": []})

        tags = {untagged}
        for tag, want in (("v0.17.0-rc.2", "v0.17.0-rc.2"), ("v0.17.0-rc.10", "v0.17.0-rc.10"), ("v0.17.0", "v0.17.0")):
            self.git("tag", "-am", tag, tag)
            revision, build_tag, _ = render(self.root)
            self.assertEqual(revision, want)
            tags.add(build_tag)
        self.assertEqual(len(tags), 4)  # another version is another image: a pushed tag is not rebuilt

        # The site's own files are no image source; a changed or new source is.
        (self.root / "installer").mkdir()
        (self.root / "installer/site.yml").write_text("a: 1\n")
        self.assertEqual(render(self.root)[0], "v0.17.0")
        new = self.root / "internal/b.go"
        new.write_text("package a\n")
        self.assertEqual(render(self.root)[0], sha)
        new.unlink()
        (self.root / "internal/a.go").write_text("package b\n")
        self.assertEqual(render(self.root)[0], sha)

    def test_an_embedded_image_record_is_a_source(self):
        """The API image embeds files of images/ (deploy/Dockerfile)."""
        record = self.root / "images/runner-release/published-v1.json"
        record.parent.mkdir(parents=True)
        record.write_text("{}\n")
        sha = self.commit()
        self.git("tag", "v0.17.0")
        revision, release, _ = render(self.root)
        self.assertEqual(revision, "v0.17.0")
        record.write_text('{"changed": true}\n')
        revision, changed, _ = render(self.root)
        self.assertEqual(revision, sha)
        record.write_text('{"changed": 2}\n')
        again = render(self.root)[1]
        record.write_text("{}\n")
        (self.root / "images/k8s-node-cleanup.sh").write_text("true\n")
        added = render(self.root)[1]
        self.assertEqual(len({release, changed, again, added}), 4)  # each is another image

    def test_the_commit_after_a_release_is_not_the_release(self):
        self.commit()
        self.git("tag", "v0.17.0")
        self.git("commit", "-qm", "two", "--allow-empty")
        self.assertEqual(render(self.root)[0], self.git("rev-parse", "HEAD"))

    def test_without_git_there_is_no_stamp(self):
        revision, tag, builds = render(self.root)
        self.assertEqual(revision, "")
        self.assertRegex(tag, r"^dev--[0-9a-f]{8}$")  # as before: a source archive still installs
        self.assertIn("REVISION=", builds[0]["args"])


if __name__ == "__main__":
    unittest.main()
