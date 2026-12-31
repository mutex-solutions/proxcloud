"""The image pipeline sends the Proxmox token only to a server whose certificate it could check. No Proxmox: a local server."""
import argparse
import http.server
import os
from pathlib import Path
import re
import ssl
import subprocess
import sys
import tempfile
import threading
import unittest
from unittest.mock import patch

IMAGES = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(IMAGES))

import build  # noqa: E402
from vm_export import coldboot  # noqa: E402


class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.server.seen.append(self.headers["Authorization"])
        body = b'{"data": {"version": "9.2"}}'
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


class PveCertificateTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        tmp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(tmp.cleanup)
        cls.dir = Path(tmp.name)

        def openssl(*args):
            subprocess.run(["openssl", *args], cwd=cls.dir, check=True, capture_output=True)
        # As Proxmox makes them: a CA without keyUsage, and a certificate for the node's own name and address, not for 127.0.0.1.
        for name in ("ca", "other"):
            (cls.dir / (name + ".cnf")).write_text(
                "[req]\ndistinguished_name=dn\nx509_extensions=ca\nprompt=no\n[dn]\nCN=PVE Cluster Manager CA " + name + "\n"
                "[ca]\nbasicConstraints=critical,CA:TRUE\nsubjectKeyIdentifier=hash\nauthorityKeyIdentifier=keyid\n")
            openssl("req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "2", "-config", name + ".cnf",
                    "-keyout", name + ".key", "-out", name + ".pem")
        (cls.dir / "leaf.ext").write_text("basicConstraints=CA:FALSE\nextendedKeyUsage=serverAuth\nauthorityKeyIdentifier=keyid\n"
                                          "subjectAltName=IP:192.0.2.11,DNS:pve1\n")
        openssl("req", "-newkey", "rsa:2048", "-nodes", "-subj", "/CN=pve1", "-keyout", "leaf.key", "-out", "leaf.csr")
        openssl("x509", "-req", "-in", "leaf.csr", "-CA", "ca.pem", "-CAkey", "ca.key", "-CAcreateserial", "-days", "2",
                "-extfile", "leaf.ext", "-out", "leaf.pem")

    def setUp(self):
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain(self.dir / "leaf.pem", self.dir / "leaf.key")
        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.server.seen, self.server.handle_error = [], lambda *a: None  # a refused handshake is expected
        self.server.socket = context.wrap_socket(self.server.socket, server_side=True)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)

    def pve(self, ca):
        env = {"PVE_URL": "https://127.0.0.1:%d" % self.server.server_port, "PVE_TOKEN_ID": "id", "PVE_TOKEN_SECRET": "secret",
               "PVE_CA_FILE": ca and str(self.dir / ca)}
        with patch.dict(os.environ, env):
            return build.PVE()

    def test_no_request_leaves_without_a_trusted_certificate(self):
        for ca in ("", "other.pem"):
            with self.subTest(ca=ca), self.assertRaisesRegex(SystemExit, "certificate of Proxmox is not trusted.*PVE_CA_FILE"):
                self.pve(ca).call("GET", "/version")
        self.assertEqual(self.server.seen, [])

    def test_the_cluster_ca_or_the_certificate_itself_is_enough_under_any_address(self):
        for ca in ("ca.pem", "leaf.pem"):
            with self.subTest(ca=ca):
                pve = self.pve(ca)
                self.assertEqual(pve.call("GET", "/version"), {"version": "9.2"})
                self.assertTrue(coldboot.Client(pve).tls_verified)
        self.assertEqual(self.server.seen, ["PVEAPIToken=id=secret"] * 2)

    def test_packer_gets_the_ca_for_the_build_and_not_for_the_plugin_download(self):
        a = argparse.Namespace(os="debian-13", node="n", storage="s", bridge="b", vlan=0, build_ip="192.0.2.40/24",
                               build_gateway="192.0.2.1", nameserver="")
        env = {"PVE_URL": "https://pve.invalid", "PVE_TOKEN_ID": "id", "PVE_TOKEN_SECRET": "secret", "PVE_CA_FILE": "ca.pem"}
        with patch.dict(os.environ, env, clear=True), patch.object(build.subprocess, "run") as run:
            build.packer(a, 9200, 9201, "image", "version")
        self.assertEqual([(c.args[0][1], c.kwargs["env"].get("SSL_CERT_FILE")) for c in run.call_args_list],
                         [("init", None), ("build", os.path.abspath("ca.pem"))])

    def test_nothing_in_the_pipeline_skips_the_check(self):
        skips = re.compile(r"_create_unverified_context|CERT_NONE|insecure_skip_tls_verify\s*=\s*true|\bcurl\b[^|;\n]*\s(-[a-zA-Z]*k|--insecure)\b")
        self.assertRegex("curl -fsSk -H x", skips)
        found = [str(p.relative_to(IMAGES)) for p in IMAGES.rglob("*") if p.is_file() and "tests" not in p.relative_to(IMAGES).parts
                 and "__pycache__" not in p.parts and skips.search(p.read_text(errors="replace"))]
        self.assertEqual(found, [])


if __name__ == "__main__":
    unittest.main()
