#!/usr/bin/env python3
"""Frontend builder/runtime contract: the image's declarations, and what its entrypoint writes at start.
Not a test of a built image or of a browser: the entrypoint runs here with its output folders moved and nginx a
no-op, and nginx.conf is served by the runtime stage's base image over stand-in files (ConsoleRoutesTests, docker)."""
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import time
import unittest
import urllib.error
import urllib.request

import yaml

ROOT = Path(__file__).resolve().parents[2]


class RuntimeBaselineTests(unittest.TestCase):
    def test_exact_builder_and_runtime_tags(self):
        dockerfile = (ROOT / "web/Dockerfile").read_text(encoding="utf-8")
        self.assertEqual(re.findall(r"^FROM (.+)$", dockerfile, re.MULTILINE), [
            "node:24.22.2-alpine AS build", "nginx:1.30.9-alpine AS runtime",
        ])
        self.assertIn("ARG APP\n", dockerfile)
        self.assertIn("COPY ${APP}/package.json ${APP}/package-lock.json ./", dockerfile)
        self.assertIn("RUN npm ci", dockerfile)
        self.assertIn("COPY --from=build /app/dist /usr/share/nginx/html", dockerfile)
        self.assertIn('ENTRYPOINT ["/docker-entrypoint-proxcloud.sh"]', dockerfile)

    def test_ci_node_matches_build_series_and_patch(self):
        workflow = yaml.safe_load((ROOT / ".github/workflows/test.yml").read_text(encoding="utf-8"))
        steps = workflow["jobs"]["spa-smoke"]["steps"]
        setup = [step for step in steps if str(step.get("uses", "")).startswith("actions/setup-node@")]
        self.assertEqual(len(setup), 1)
        self.assertEqual(setup[0]["with"]["node-version"], "24.22.2")
        self.assertNotIn("node-version-file", setup[0]["with"])


def without_controls(value):
    return re.sub(r"[\x00-\x1f]", "", value)


class EntrypointTests(unittest.TestCase):
    """web/docker-entrypoint.sh: config.js keeps every value inside its string, and the headers hold (#580)."""

    # A quote, a backslash, "<" and a newline in values a deployment sets. The issuer's host is not a host
    # at all: no part of it may reach the policy, which is written into an nginx string. The API URL's second
    # line is a URL of its own, so origin() must drop the newline before it matches.
    API_URL = 'https://api.example.test/api-v1?q="x\\y</script><script>alert(1)//\nhttps://z.example.test'
    ISSUER = 'https://auth.example.test" always; add_header X-Evil "1\n</script>'
    CLIENT_ID = 'proxcloud-ui\\"<!--'
    # One good extra source, one that would end the nginx string, and one with no scheme.
    CONNECT_SRC = 'wss://events.example.test https://evil.example.test";add_header *'

    def run_entrypoint(self, app):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        tmp = Path(tmp.name)
        script = (ROOT / "web/docker-entrypoint.sh").read_text(encoding="utf-8")
        for folder in ("/usr/share/nginx/html", "/etc/nginx/proxcloud"):
            self.assertIn(folder, script)
            script = script.replace(folder, f"{tmp}{folder}")
        (tmp / "usr/share/nginx/html").mkdir(parents=True)
        (tmp / "entrypoint.sh").write_text(script, encoding="utf-8")
        (tmp / "bin").mkdir()
        (tmp / "bin/nginx").write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
        (tmp / "bin/nginx").chmod(0o755)
        env = {"PATH": f"{tmp}/bin:{os.environ.get('PATH', os.defpath)}", "PROXCLOUD_APP": app,
               "PROXCLOUD_API_URL": self.API_URL, "PROXCLOUD_OAUTH2_ISSUER": self.ISSUER,
               "PROXCLOUD_OAUTH2_CLIENT_ID": self.CLIENT_ID, "PROXCLOUD_CSP_CONNECT_SRC": self.CONNECT_SRC}
        subprocess.run(["sh", str(tmp / "entrypoint.sh")], env=env, check=True, capture_output=True)
        return ((tmp / "usr/share/nginx/html/config.js").read_text(encoding="utf-8"),
                (tmp / "etc/nginx/proxcloud/security-headers.conf").read_text(encoding="utf-8"))

    def test_config_js_holds_the_values_it_was_given(self):
        for app in ("client", "admin"):
            with self.subTest(app=app):
                config_js, _ = self.run_entrypoint(app)
                self.assertNotIn("<", config_js)
                found = re.fullmatch(r"window\.__PROXCLOUD__ = \{\n(.*)\n\};\n", config_js, re.DOTALL)
                self.assertIsNotNone(found, config_js)
                # A JSON string is a JavaScript string literal with the same meaning, so json.loads reads the value
                # the browser reads; like JavaScript it refuses an unescaped quote and a raw newline.
                body = re.sub(r"^  (\w+): ", r'"\1": ', found.group(1), flags=re.MULTILINE)
                try:
                    config = json.loads("{" + body + "}")
                except json.JSONDecodeError as err:
                    self.fail(f"config.js is not the object it should be ({err}):\n{config_js}")
                self.assertEqual(config, {
                    "apiUrl": without_controls(self.API_URL), "authIssuer": without_controls(self.ISSUER),
                    "authClientId": self.CLIENT_ID, "authScope": "openid profile email", "allowInsecureAuth": False,
                })

    def test_security_headers_and_policy(self):
        for app in ("client", "admin"):
            with self.subTest(app=app):
                _, conf = self.run_entrypoint(app)
                lines = [line for line in conf.splitlines() if line and not line.startswith("#")]
                headers = re.findall(r'^add_header ([A-Za-z-]+) "([^"]*)" always;$', conf, re.MULTILINE)
                self.assertEqual(len(headers), len(lines), conf)  # nothing but whole add_header lines
                headers = dict(headers)
                self.assertEqual(headers.get("X-Content-Type-Options"), "nosniff")
                self.assertEqual(headers.get("X-Frame-Options"), "DENY")
                self.assertIn("Content-Security-Policy", headers)
                csp = headers["Content-Security-Policy"]
                policy = {d.split()[0]: d.split()[1:] for d in csp.split("; ")}
                self.assertEqual(policy["default-src"], ["'self'"])
                self.assertEqual(policy["object-src"], ["'none'"])
                self.assertEqual(policy["frame-ancestors"], ["'none'"])
                self.assertEqual(policy["form-action"], ["'self'"] + (["https://github.com"] if app == "admin" else []))
                self.assertIn("'self'", policy["script-src"])
                self.assertNotIn("'unsafe-inline'", policy["script-src"])
                self.assertNotIn("'unsafe-eval'", policy["script-src"])
                # The API origin and the good extra source reach the policy; nothing of the hostile issuer or
                # of the refused extra sources does.
                self.assertIn("https://api.example.test", policy["connect-src"])
                self.assertIn("wss://events.example.test", policy["connect-src"])
                self.assertNotIn("*", policy["connect-src"])
                self.assertNotIn("evil.example.test", conf)
                self.assertNotIn("auth.example.test", conf)
                self.assertNotIn("X-Evil", conf)


@unittest.skipUnless(shutil.which("docker") or os.environ.get("GITHUB_ACTIONS"), "needs docker (CI always has it)")
class ConsoleRoutesTests(unittest.TestCase):
    """web/nginx.conf served by the nginx of the runtime image: what is not a console's answers 404, and every
    route of the single-page app still gets the page."""

    # (method, path, status, served file or None)
    ROUTES = [
        # An MCP client pointed at a console name must not get the page with 200 (it reads HTML as metadata).
        ("GET", "/mcp", 404, None),
        ("POST", "/mcp", 404, None),
        ("GET", "/mcp/", 404, None),
        ("GET", "/mcp/sse", 404, None),
        ("GET", "/MCP", 404, None),
        ("POST", "/MCP", 404, None),
        ("GET", "/MCP/", 404, None),
        ("GET", "/.well-known", 404, None),
        ("GET", "/.well-known/", 404, None),
        ("GET", "/.WELL-KNOWN/oauth-protected-resource", 404, None),
        ("GET", "/.well-known/oauth-protected-resource", 404, None),
        ("GET", "/.well-known/oauth-protected-resource/mcp", 404, None),
        ("GET", "/.well-known/oauth-authorization-server", 404, None),
        ("GET", "/.well-known/openid-configuration", 404, None),
        # The app's own routes, deep links included, fall back to the page as before.
        ("GET", "/", 200, "index.html"),
        ("GET", "/dashboard", 200, "index.html"),
        ("GET", "/github/builds/callback?code=test-code&state=test-state", 200, "index.html"),
        ("GET", "/join-organization?invite-token=test-org-invite", 200, "index.html"),
        ("GET", "/sso/org-x", 200, "index.html"),
        ("GET", "/p/prj-aurora/servers", 200, "index.html"),
        ("GET", "/system/hmac-keys", 200, "index.html"),
        ("GET", "/docs/reference/mcp-server", 200, "index.html"),
        ("GET", "/mcp-server", 200, "index.html"),  # only starts like /mcp: still the app's
        ("GET", "/well-known/x", 200, "index.html"),
        # Files keep their own answers.
        ("GET", "/assets/app-1a2b.js", 200, "assets/app-1a2b.js"),
        ("GET", "/assets/gone.js", 404, None),
        ("GET", "/config.js", 200, "config.js"),
    ]
    FILES = {"index.html": "<!doctype html><title>console</title>", "assets/app-1a2b.js": "console.log(1)",
             "config.js": "window.__PROXCLOUD__ = {};"}

    def test_routes(self):
        dockerfile = (ROOT / "web/Dockerfile").read_text(encoding="utf-8")
        image = re.search(r"^FROM (nginx:\S+) AS runtime$", dockerfile, re.MULTILINE).group(1)
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        tmp = Path(tmp.name)
        for name, text in {**{f"html/{k}": v for k, v in self.FILES.items()},
                           "headers/security-headers.conf": 'add_header X-Content-Type-Options "nosniff" always;\n'}.items():
            (tmp / name).parent.mkdir(parents=True, exist_ok=True)
            (tmp / name).write_text(text, encoding="utf-8")
        for path in [tmp, *tmp.rglob("*")]:  # nginx's worker is another user
            path.chmod(0o755 if path.is_dir() else 0o644)
        box = subprocess.run(
            ["docker", "run", "-d", "--rm", "-p", "127.0.0.1::80",
             "-v", f"{ROOT / 'web/nginx.conf'}:/etc/nginx/conf.d/default.conf:ro",
             "-v", f"{tmp / 'html'}:/usr/share/nginx/html:ro", "-v", f"{tmp / 'headers'}:/etc/nginx/proxcloud:ro", image],
            check=True, capture_output=True, text=True).stdout.strip()
        self.addCleanup(subprocess.run, ["docker", "rm", "-f", box], capture_output=True)
        checked = subprocess.run(["docker", "exec", box, "nginx", "-t"], capture_output=True, text=True)
        self.assertEqual(checked.returncode, 0, checked.stderr)
        port = subprocess.run(["docker", "port", box, "80/tcp"], check=True, capture_output=True,
                              text=True).stdout.split()[0].rsplit(":", 1)[1]

        def ask(method, path):
            req = urllib.request.Request(f"http://127.0.0.1:{port}{path}", method=method,
                                         data=b"{}" if method == "POST" else None)
            try:
                with urllib.request.urlopen(req, timeout=10) as res:
                    return res.status, res.headers, res.read().decode()
            except urllib.error.HTTPError as err:
                with err:
                    return err.code, err.headers, err.read().decode()

        for _ in range(50):  # the listener is up a moment after the container
            try:
                ask("GET", "/")
                break
            except OSError:
                time.sleep(0.2)
        for method, path, status, served in self.ROUTES:
            with self.subTest(method=method, path=path):
                got, headers, body = ask(method, path)
                self.assertEqual(got, status)
                self.assertEqual(headers.get("X-Content-Type-Options"), "nosniff")  # every location includes the file
                if path.startswith(("/github/builds/callback?", "/join-organization?")):
                    self.assertEqual(headers.get("Referrer-Policy"), "no-referrer")
                    self.assertEqual(headers.get("Cache-Control"), "no-store")
                if served:
                    self.assertEqual(body, self.FILES[served])
                else:
                    self.assertNotIn("<title>console</title>", body)
        logs = subprocess.run(["docker", "logs", box], check=True, capture_output=True, text=True)
        self.assertNotIn("test-org-invite", logs.stdout + logs.stderr)


class ConsoleMetadataGuardTests(unittest.TestCase):
    """The console's nginx guard is offline-checkable: the API/MCP metadata paths and their case variants answer 404,
    while the SPA's own routes still fall through to the page. This complements the Docker-backed ConsoleRoutesTests."""

    PATH_RE = re.compile(r"location\s+(~\*?)\s+(\S+)\s*\{")

    def test_metadata_guard_matches_case_and_bare_well_known(self):
        conf = (ROOT / "web/nginx.conf").read_text(encoding="utf-8")
        match = self.PATH_RE.search(conf)
        self.assertIsNotNone(match, "console nginx.conf has no regex location for the metadata guard")
        flags = re.IGNORECASE if match.group(1) == "~*" else 0
        guard = re.compile(match.group(2).replace(r"\/", "/"), flags)
        for path in ("/mcp", "/mcp/", "/mcp/sse", "/MCP", "/Mcp/", "/.well-known", "/.well-known/",
                     "/.WELL-KNOWN/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"):
            self.assertRegex(path, guard)
        for path in ("/", "/mcp-server", "/well-known/x", "/MCP-server", "/api/v1/mcp"):
            self.assertNotRegex(path, guard)


if __name__ == "__main__":
    unittest.main(verbosity=2)
