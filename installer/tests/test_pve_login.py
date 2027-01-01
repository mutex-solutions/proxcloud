#!/usr/bin/env python3
"""What the installer logs in to, against TLS servers on this machine: a certificate that is not the pinned one, and that no
given CA vouches for, gets no request at all, from the commands that run without stage 00 too. No Proxmox, no TrueNAS.

Run with the installer venv: python installer/tests/test_pve_login.py (needs openssl)
"""
import json
import os
import re
import ssl
import subprocess
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

INSTALLER = Path(__file__).resolve().parent.parent
PLAYBOOKS = INSTALLER / "playbooks"
TOKEN = {"pve_token_id": "root@pam!installer", "pve_token_secret": "login-secret"}
ANSWERS = {"/api2/json/storage": {"data": []}, "/api2/json/nodes": {"data": [{"node": "pve1", "status": "online"}]},
           "/api2/json/access/ticket": {"data": {"ticket": "t", "CSRFPreventionToken": "c"}},
           "/api/v2.0/docker": {"pool": "tank"}}


class Login(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        tmp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(tmp.cleanup)
        cls.dir = Path(tmp.name)
        for ca in ("ca", "other-ca"):
            cls.openssl("req", "-x509", "-subj", "/CN=" + ca, "-keyout", ca + ".key", "-out", ca + ".pem", "-addext", "keyUsage=critical,keyCertSign")
        for name, san in (("node", "IP:127.0.0.1"), ("renewed", "IP:127.0.0.1"), ("elsewhere", "IP:192.0.2.1")):
            (cls.dir / "ext").write_text("subjectAltName=" + san)
            cls.openssl("req", "-subj", "/CN=" + name, "-keyout", name + ".key", "-out", name + ".csr")
            subprocess.run(["openssl", "x509", "-req", "-in", name + ".csr", "-CA", "ca.pem", "-CAkey", "ca.key", "-CAcreateserial", "-days", "2",
                            "-extfile", "ext", "-out", name + ".pem"], cwd=cls.dir, check=True, capture_output=True)

    @classmethod
    def openssl(cls, *args):
        subprocess.run(["openssl", args[0], "-newkey", "rsa:2048", "-nodes", *args[1:]], cwd=cls.dir, check=True, capture_output=True)

    def pin(self, name):
        out = subprocess.run(["openssl", "x509", "-in", name + ".pem", "-noout", "-fingerprint", "-sha256"], cwd=self.dir, check=True, capture_output=True, text=True)
        return out.stdout.strip().split("=")[1]

    def run_play(self, shows, playbook="71-remove-node.yml", site=None, vault=TOKEN, pinned=None, **settings):
        """(exit code, output, requests, pin file afterwards) of a playbook against a server that shows this certificate."""
        asked = []

        class Server(BaseHTTPRequestHandler):
            def reply(self):
                self.rfile.read(int(self.headers.get("Content-Length") or 0))
                asked.append((self.command, self.path, self.headers.get("Authorization") or self.headers.get("Cookie")))
                self.send_response(200 if self.path in ANSWERS else 401)
                self.end_headers()
                self.wfile.write(json.dumps(ANSWERS.get(self.path)).encode())

            do_GET = do_POST = do_PUT = reply

            def log_message(self, *_):
                pass

        class Quiet(ThreadingHTTPServer):
            def handle_error(self, *_):  # a client that goes away after the handshake
                pass

        server = Quiet(("127.0.0.1", 0), Server)
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain(self.dir / (shows + ".pem"), self.dir / (shows + ".key"))
        server.socket = context.wrap_socket(server.socket, server_side=True)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        url = "https://127.0.0.1:%d" % server.server_port
        nas = playbook.startswith("45")
        with tempfile.TemporaryDirectory() as fresh:
            site = Path(site or fresh)
            file = site / "generated" / ("nas-fingerprint" if nas else "pve-fingerprint")
            if pinned:
                file.parent.mkdir(exist_ok=True)
                file.write_text(self.pin(pinned) + "\n")
            pc = {"nas": {"host": "127.0.0.1", "api_url": url, **settings}, "object_store": {"mode": "truenas-app"}} if nas else {"pve": {"api_url": url, **settings}}
            (site / "hosts.json").write_text(json.dumps({"all": {"children": {"mgmt": {"hosts": {"mgmt1": {
                "ansible_connection": "local", "ansible_python_interpreter": sys.executable}}}}}}))
            (site / "probe.yml").write_text(json.dumps([{"hosts": "localhost", "gather_facts": False, "tasks": [  # what mgmt-probe.yml sets
                {"ansible.builtin.set_fact": {"pc_mgmt_target": "mgmt1"}}]}]))
            extra = {"pc_node": "gone", "pc_site_dir": str(site), "proxcloud": pc, "proxcloud_vault": vault}
            done = subprocess.run([str(Path(sys.executable).parent / "ansible-playbook"), "-i", str(site / "hosts.json"), "-e", json.dumps(extra),
                                   str(site / "probe.yml"), str(PLAYBOOKS / playbook)], capture_output=True, text=True, cwd=INSTALLER,
                                  env={**os.environ, "ANSIBLE_CONFIG": str(INSTALLER / "ansible.cfg")})
            left = file.read_text().strip() if file.exists() else None
        server.shutdown()
        server.server_close()
        out = " ".join((done.stdout + done.stderr).split())
        self.assertNotIn("login-secret", out)
        return done.returncode, out, asked, left

    def refused(self, *args, **how):
        code, out, asked, left = self.run_play(*args, **how)
        self.assertNotEqual(code, 0, out)
        self.assertEqual(asked, [], out)
        self.assertIn("Nothing was sent. If it was renewed on purpose", out)
        return out, left

    def logs_in(self, *args, **how):
        code, out, asked, left = self.run_play(*args, **how)
        self.assertIn("gone is not a member of the cluster", out)  # the first check after the login
        self.assertEqual([(m, p) for m, p, _ in asked][-2:], [("GET", "/api2/json/storage"), ("GET", "/api2/json/nodes")])
        self.assertTrue(asked[-1][2])
        return out, left

    def test_another_certificate_gets_no_login(self):
        out, left = self.refused("renewed", pinned="node")
        self.assertIn(self.pin("renewed"), out)
        self.assertEqual(left, self.pin("node"))
        # The password goes in a task that hides its output: the reason must still be readable.
        self.refused("renewed", pinned="node", vault={"pve_password": "login-secret"})
        # The inventory's own pin counts, not what an earlier run recorded.
        self.refused("renewed", pinned="renewed", fingerprint=self.pin("node"))
        self.logs_in("renewed", pinned="node", fingerprint=self.pin("renewed").replace(":", "").lower())

    def test_first_contact_is_recorded_and_said(self):
        with tempfile.TemporaryDirectory() as site:
            out, left = self.logs_in("node", site=site)
            self.assertIn("First contact with 127.0.0.1", out)
            self.assertEqual(left, self.pin("node"))
            out, _ = self.logs_in("node", site=site, vault={"pve_password": "login-secret"})
            self.assertNotIn("First contact", out)
            self.refused("renewed", site=site)

    def test_the_cluster_ca(self):
        ca, other = ((self.dir / f).read_text() for f in ("ca.pem", "other-ca.pem"))
        self.logs_in("renewed", pinned="node", cluster_ca=ca)
        self.refused("node", cluster_ca=other)
        self.refused("elsewhere", cluster_ca=ca)  # signed, for another address
        self.logs_in("elsewhere", pinned="elsewhere", cluster_ca=ca)  # an address only a forward has: the pin of an earlier run

    def test_truenas(self):
        vault = {"truenas_api_key": "login-secret"}
        play = "45-truenas-app.yml"
        self.refused("renewed", playbook=play, pinned="node", vault=vault)
        self.refused("renewed", playbook=play, fingerprint=self.pin("node"), vault=vault)
        _, out, asked, left = self.run_play("node", playbook=play, vault=vault)
        self.assertIn("First contact with 127.0.0.1", out)
        self.assertEqual(left, self.pin("node"))
        self.assertEqual(asked[0], ("GET", "/api/v2.0/docker", "Bearer login-secret"))

    def test_no_login_over_plain_http(self):
        done = subprocess.run([sys.executable, str(INSTALLER / "library/pinned_uri.py")], capture_output=True, text=True,
                              input=json.dumps({"ANSIBLE_MODULE_ARGS": {"url": "http://192.0.2.1/api", "headers": {"Authorization": "x-secret"}}}))
        self.assertIn("only sent over https", json.loads(done.stdout)["msg"])

    def test_no_stage_has_another_way_to_the_api(self):
        for f in sorted(PLAYBOOKS.rglob("*.yml")):
            text = f.read_text()
            self.assertNotIn("validate_certs: false", text, f.name)
            self.assertIsNone(re.search(r"ansible\.builtin\.uri:[^\n]*\n?[^\n]*\{\{ (pc_api|vm_api|vm_path|nas_api) ", text), f.name)

    def test_the_guide_names_the_programs_that_do_not_check(self):
        """The storage driver and the machine provider get a Proxmox token and accept any certificate. The
        guide must name each stage that gives them one; a program that learns to check leaves this list and the guide."""
        root = INSTALLER.parent
        services = (root / "installer/playbooks/files/services-platform.sh").read_text()
        self.assertIn("/api2/json\n    insecure: true", services)
        self.assertIn("--from-file=config.yaml=/dev/stdin", services)
        self.assertNotIn("/tmp/pc-csi", services)
        given = re.compile(r"^ +CSI_TOKEN_SECRET:|(?:services|sandbox)-cluster\.yml\.j2", re.M)
        stages = {f.name for f in PLAYBOOKS.rglob("*.yml") if given.search(f.read_text())}
        self.assertEqual(stages, {"50-services-cluster.yml", "55-sandbox-cluster.yml"})
        guide = (root / "docs/install.md").read_text().split("**Not checked yet:**")[1].split("\n#")[0]
        for stage in stages:
            self.assertIn(stage, guide)


if __name__ == "__main__":
    unittest.main()
