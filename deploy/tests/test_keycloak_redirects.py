#!/usr/bin/env python3
"""deploy/scripts/kc-add-proxcloud-pg-redirects.sh against a fake kubectl and curl: the admin password and the token
reach curl on its standard input, never as arguments, which every user of the machine can read.

  python3 deploy/tests/test_keycloak_redirects.py
"""
import base64
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).resolve().parents[1] / "scripts/kc-add-proxcloud-pg-redirects.sh"
CURL = r"""#!/usr/bin/env python3
import json, os, sys
args = " ".join(sys.argv[1:])
with open(os.environ["OUT"], "a") as f:
    f.write(json.dumps([args, sys.stdin.read()]) + "\n")
if "openid-connect/token" in args:
    print('{"access_token":"the-token"}')
elif "?clientId=" in args:
    print('[{"id":"uuid-1","redirectUris":[],"webOrigins":[]}]')
elif "PUT" in args:
    print("PUT status: 204")
else:
    print('{"redirectUris":[],"webOrigins":[]}')
"""


class KeycloakRedirectsTest(unittest.TestCase):
    def test_password_and_token_are_no_arguments(self):
        password = "pass word&%"
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "calls"
            for name, text in {"curl": CURL, "kubectl": "#!/bin/sh\nprintf %s " + base64.b64encode(password.encode()).decode() + "\n"}.items():
                (Path(tmp) / name).write_text(text)
                (Path(tmp) / name).chmod(0o755)
            run = subprocess.run(["bash", SCRIPT], capture_output=True, text=True, env={
                "PATH": tmp + ":" + os.environ["PATH"], "OUT": str(out), "KUBE_CONTEXT": "fixture", "NAMESPACE": "pc",
                "KC_URL": "https://auth.example.com", "UI_HOST": "ui.example.com", "ADMIN_HOST": "admin.example.com"})
            self.assertEqual(run.returncode, 0, run.stderr)
            calls = [json.loads(line) for line in out.read_text().splitlines()]
        self.assertEqual(len(calls), 7)  # the token, then for each of two clients: find, update, read back
        self.assertIn("--data-urlencode password@-", calls[0][0])
        self.assertEqual(calls[0][1], password)
        update = json.loads(calls[2][0].partition(" -d ")[2])
        self.assertEqual((update["redirectUris"], update["webOrigins"], update["attributes"]), (
            ["https://ui.example.com/*"], ["https://ui.example.com"], {"post.logout.redirect.uris": "https://ui.example.com/*"}))
        for args, stdin in calls[1:]:
            self.assertIn("-H @-", args)
            self.assertEqual(stdin, "Authorization: Bearer the-token\n")
        for args, _ in calls:
            self.assertNotIn(password, args)
            self.assertNotIn("the-token", args)
        self.assertNotIn(password, run.stdout + run.stderr)


if __name__ == "__main__":
    unittest.main()
