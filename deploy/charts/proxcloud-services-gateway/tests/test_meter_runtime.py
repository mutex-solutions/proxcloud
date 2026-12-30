"""Opt-in: real rendered HAProxy + loopback fixture, no RustFS or lab required."""

from concurrent.futures import ThreadPoolExecutor
from datetime import datetime
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import re
import socket
import ssl
import subprocess
import tempfile
from threading import Thread
import time
import unittest
from uuid import UUID, uuid4

from test_render import VALUES, render


class S3Fixture(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def reply(self, body, status=200):
        self.send_response(status)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)

    def do_GET(self):
        if self.path.startswith("/fixture/denied"):
            self.reply(b"denied", 403)
        elif self.headers.get("Range") == "bytes=0-12":
            self.reply(b"r" * 13, 206)
        else:
            self.reply(b"x" * 2241)

    do_HEAD = do_GET

    def do_PUT(self):
        self.reply(b"")

    def log_message(self, *_args):
        pass


@unittest.skipUnless(os.getenv("S3_METER_TEST_HAPROXY"), "set to a locally cached HAProxy image")
class GatewayMeterRuntimeTest(unittest.TestCase):
    def test_three_clients_count_requests_and_wire_bytes(self):
        with tempfile.TemporaryDirectory() as tmp, ThreadingHTTPServer(("127.0.0.1", 0), S3Fixture) as backend:
            Thread(target=backend.serve_forever, daemon=True).start()
            self.addCleanup(backend.shutdown)
            cfg = next(x["data"]["haproxy.cfg"] for x in render(VALUES) if x["kind"] == "ConfigMap")
            with socket.socket() as listener:
                listener.bind(("127.0.0.1", 0))
                port = listener.getsockname()[1]
            ident = uuid4().hex[:12]
            cfg = cfg.replace("0.0.0.0:8443", f"127.0.0.1:{port}").replace("abns@first-read", f"abns@meter-{ident}")
            # The operator/admin frontends aren't under test. Avoid binding to
            # external interfaces or conflicting with local services.
            cfg = re.sub(r"(?s)\nfrontend tenant_admin_https\n.*", "\n", cfg)
            cfg = cfg.replace("objectstore-svc.tenant-store.svc.cluster.local:9000", f"127.0.0.1:{backend.server_port}")
            folder = Path(tmp)
            folder.chmod(0o755)
            (folder / "haproxy.cfg").write_text(cfg)
            cert = folder / "server.pem"
            host = VALUES["s3"]["hostname"]
            subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                            "-subj", f"/CN={host}", "-addext", f"subjectAltName=DNS:{host}",
                            "-keyout", str(cert) + ".key", "-out", str(cert)], check=True, capture_output=True)
            Path(str(cert) + ".key").chmod(0o644)
            name = f"s3-meter-runtime-{ident}"
            self.addCleanup(subprocess.run, ["docker", "rm", "-f", name], capture_output=True)
            subprocess.run(["docker", "run", "--pull=never", "-d", "--name", name, "--network", "host",
                            "--user", "10001:10001", "--read-only", "--cap-drop", "ALL",
                            "-v", f"{folder}:/etc/gateway/config:ro", "-v", f"{folder}:/etc/gateway/tls:ro",
                            os.environ["S3_METER_TEST_HAPROXY"], "haproxy", "-W", "-db", "-f", "/etc/gateway/config/haproxy.cfg"],
                           check=True, capture_output=True)

            def logs():
                return subprocess.run(["docker", "logs", name], check=True, text=True, capture_output=True)

            for _ in range(60):
                try:
                    with socket.create_connection(("127.0.0.1", port), timeout=0.1):
                        break
                except OSError:
                    time.sleep(0.05)
            else:
                self.fail(logs().stderr)

            context = ssl.create_default_context(cafile=str(cert))

            def client(method, target, extra=""):
                # Count plaintext HTTP bytes independently of HAProxy. Fresh
                # client connections avoid any ambiguity over response framing.
                with socket.create_connection(("127.0.0.1", port), timeout=3) as conn:
                    with context.wrap_socket(conn, server_hostname=host) as tls:
                        tls.sendall(f"{method} {target} HTTP/1.1\r\nHost: {host}\r\nConnection: close\r\n{extra}\r\n".encode())
                        with tls.makefile("rb") as stream:
                            reply = stream.read()
                return int(reply.split()[1]), len(reply), len(reply.partition(b"\r\n\r\n")[2])

            before = int(time.time())
            with ThreadPoolExecutor(3) as pool:
                args = [("GET", "/fixture/private-key?X-Amz-Signature=never-log-this", "Range: bytes=0-12\r\n"),
                        ("HEAD", "/fixture/private-key", ""), ("PUT", "/fixture/private-key", "Content-Length: 0\r\n")]
                counted = dict(zip((x[0] for x in args), pool.map(lambda x: client(*x), args)))
            after = int(time.time())
            self.assertEqual({k: v[0] for k, v in counted.items()}, {"GET": 206, "HEAD": 200, "PUT": 200})

            seen = []
            for _ in range(20):
                stdout = logs().stdout
                seen = [json.loads(line) for line in stdout.splitlines() if line.startswith('{"record":"s3_usage"')]
                if len(seen) >= 3:
                    break
                time.sleep(0.05)
            seen = [e for e in seen if e["bucket"] == "fixture"]
            self.assertEqual(len(seen), 3, seen)
            self.assertEqual(len({UUID(e["event_id"]) for e in seen}), 3)
            for e in seen:
                self.assertEqual(UUID(e["event_id"]).version, 4)
                self.assertEqual(e["host"], host)
                self.assertEqual(e["scope"], "object")
                status, response, body = counted[e["method"]]
                self.assertEqual(e["status"], status)
                # %B is HAProxy's HTTP accounting counter; it need not
                # include every bit of framing or gateway-added header text.
                self.assertLessEqual(body, e["bytes_sent"], (seen, counted))
                self.assertLessEqual(e["bytes_sent"], response, (seen, counted))
                started = datetime.strptime(e["started_at"], "%d/%b/%Y:%H:%M:%S %z").timestamp()
                self.assertLessEqual(before, started)
                self.assertLessEqual(started, after)
            self.assertNotIn("private-key", stdout)
            self.assertNotIn("never-log-this", stdout)
