#!/usr/bin/env python3
"""Frontend builder/runtime contract: the image's declarations, and what its entrypoint writes at start.
Not an image or browser test: the entrypoint runs here with its output folders moved and nginx a no-op."""
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import unittest

import yaml

ROOT = Path(__file__).resolve().parents[2]


class RuntimeBaselineTests(unittest.TestCase):
    def test_exact_builder_and_runtime_tags(self):
        dockerfile = (ROOT / "web/Dockerfile").read_text(encoding="utf-8")
        self.assertEqual(re.findall(r"^FROM (.+)$", dockerfile, re.MULTILINE), [
            "node:24.22.2-alpine AS build", "nginx:1.30.7-alpine AS runtime",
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


if __name__ == "__main__":
    unittest.main(verbosity=2)
