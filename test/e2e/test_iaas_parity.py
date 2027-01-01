#!/usr/bin/env python3
"""The parts of iaas_parity.py that read the API's answers, against a fake API: a server create answers 202 with
its row in BUILD, and a refusal the build meets is the row's ERROR fault (docs/api.md). Run: python3 test/e2e/test_iaas_parity.py
"""
import http.server
import json
import os
import threading
import unittest


class FakeAPI(http.server.BaseHTTPRequestHandler):
    """POST /project/p1/cloud answers `created`, an action `action`, a DELETE `deleted`; GET /project/p1/cloud/{id} answers the next of `reads`."""

    created = (202, {})
    action = (409, {})
    deleted = (202, {})
    reads = []

    def log_message(self, *args):
        pass

    def answer(self, status, data):
        raw = json.dumps({"data": data}).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_POST(self):
        self.rfile.read(int(self.headers.get("Content-Length", 0)))
        self.answer(*(FakeAPI.action if self.path.endswith("/action") else FakeAPI.created))

    def do_DELETE(self):
        self.answer(*FakeAPI.deleted)

    def do_GET(self):
        self.answer(200, FakeAPI.reads.pop(0))


server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), FakeAPI)
threading.Thread(target=server.serve_forever, daemon=True).start()
os.environ.update({
    "E2E_API": f"http://127.0.0.1:{server.server_address[1]}/api/v1", "E2E_TOKEN": "t", "E2E_PROJECT": "p1",
    "E2E_FLAVOR": "f", "E2E_IMAGE": "debian", "E2E_IMAGE2": "ubuntu", "E2E_POLL": "0.01",
})
import iaas_parity  # noqa: E402  (reads the environment above)


def row(status, external="pc-build-1796000000-0123456789ab", fault=None):
    srv = {"name": "s", "status": status}
    if fault:
        srv["fault"] = {"message": fault}
    return {"id": "r1", "type": "SERVER", "externalId": external, "data": {"server": srv, "jobId": "j1"}}


class ServerCreate(unittest.TestCase):
    def setUp(self):
        iaas_parity.made.clear()
        iaas_parity.failures.clear()

    def test_a_create_that_answers_202_is_read_until_built(self):
        FakeAPI.created = (202, row("BUILD"))
        FakeAPI.reads = [row("BUILD"), row("ACTIVE", external="501")]
        got = iaas_parity.create("SERVER", name="s")
        self.assertEqual(got["externalId"], "501")
        self.assertEqual(iaas_parity.made, ["r1"])

    def test_a_build_that_fails_stops_the_run_and_its_row_is_cleaned_up(self):
        FakeAPI.created = (202, row("BUILD"))
        FakeAPI.reads = [row("ERROR", fault="No capacity")]
        with self.assertRaises(SystemExit) as e:
            iaas_parity.create("SERVER", name="s")
        self.assertIn("No capacity", str(e.exception))
        self.assertEqual(iaas_parity.made, ["r1"])

    def test_the_seed_refusal_is_read_from_the_failed_build(self):
        iaas_parity.ISO_PRIV = False
        FakeAPI.created = (202, row("BUILD"))
        FakeAPI.reads = [row("ERROR", fault="The provider's API token needs Datastore.AllocateTemplate")]
        iaas_parity.seed_server("net")
        self.assertEqual(iaas_parity.failures, [])
        self.assertEqual(iaas_parity.made, ["r1"])

    def test_the_seed_refusal_of_the_request_still_counts(self):
        iaas_parity.ISO_PRIV = False
        FakeAPI.created = (409, {"message": "needs Datastore.AllocateTemplate"})
        iaas_parity.seed_server("net")
        self.assertEqual(iaas_parity.failures, [])
        self.assertEqual(iaas_parity.made, [])

    def test_a_network_with_its_own_gateway(self):
        net = {"cidr": "192.0.2.0/24", "gateway": "192.0.2.1", "gatewayMode": "customer", "snat": False}
        FakeAPI.created = (200, {"id": "n1", "type": "NETWORK", "data": {"network": net}})
        FakeAPI.action, FakeAPI.deleted = (409, {}), (202, {})
        iaas_parity.customer_gateway()
        self.assertEqual((iaas_parity.failures, iaas_parity.made), ([], []))

        # An API that ignores gatewayMode makes an ordinary network, which takes both actions. What stays is cleaned up.
        del net["gatewayMode"]
        net["snat"] = True
        FakeAPI.action, FakeAPI.deleted = (200, {}), (409, {})
        iaas_parity.customer_gateway()
        self.assertEqual((len(iaas_parity.failures), iaas_parity.made), (4, ["n1"]))


if __name__ == "__main__":
    unittest.main()
