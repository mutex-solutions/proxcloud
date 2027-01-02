#!/usr/bin/env python3
"""Offline checks for vpn_drill.py. No provider, real token or lab is used."""
import contextlib
import io
import json
import socket
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

import vpn_drill as vpn


class DrillTest(unittest.TestCase):
    def test_modes_are_independent(self):
        for way in vpn.WAYS:
            self.assertEqual(vpn.modes(way, {way: {}}), (way,))
            self.assertEqual(vpn.modes("downgrade", {way: {}}), (way,))
        self.assertEqual(vpn.modes("downgrade", dict.fromkeys(vpn.WAYS)), vpn.WAYS)
        with self.assertRaises(vpn.Failure):
            vpn.modes("headscale", {"tailscale": {}})

    def test_timeout_uses_elapsed_time(self):
        read = Mock(return_value=None)
        with (patch.object(vpn.time, "monotonic", side_effect=[0, 0, 1, 2]),
              patch.object(vpn.time, "sleep") as sleep, self.assertRaises(vpn.Failure)):
            vpn.wait(read, 2, interval=10)
        read.assert_called_once()
        sleep.assert_called_once_with(1)

    def test_fixture_must_be_private_and_paths_are_scoped(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp, "fixture")
            path.write_text('{"disposable":true}')
            path.chmod(0o600)
            self.assertEqual(vpn.private_fixture(path), {"disposable": True})
            link = Path(tmp, "link")
            link.symlink_to(path)
            with self.assertRaises(OSError):
                vpn.private_fixture(link)
            path.chmod(0o640)
            with self.assertRaises(vpn.Failure):
                vpn.private_fixture(path)
        for rid in ("../outside", "a/b", "a%2fb", "a?project=prod"):
            with self.assertRaises(vpn.Failure):
                vpn.row_id(rid)
        for url in ("http://example.com/api/v1", "https://me:secret@example.com/api/v1",
                    "https://example.com/api/v1?token=secret"):
            with self.assertRaises(vpn.Failure):
                vpn.api_url(url)

    def test_response_envelope_expected_status_and_no_redirect(self):
        tokens = dict(zip(("operator", "operator_reader", "manager", "manage_only", "reader", "foreign"),
                          ("test-a", "test-b", "test-c", "test-d", "test-e", "test-f")))
        api = vpn.API(["https://one.example.com/api/v1", "https://two.example.com/api/v1"], tokens)
        response = io.BytesIO(json.dumps({"data": {"id": "r1"}}).encode())
        response.code, response.headers = 202, {}
        api.opener = Mock()
        api.opener.open.return_value = response
        status, data, _ = api.call("POST", "/project/p1/cloud?serviceId=s1", replica=1, expected=(202,))
        req = api.opener.open.call_args.args[0]
        self.assertEqual(req.full_url, "https://two.example.com/api/v1/project/p1/cloud?serviceId=s1")
        self.assertEqual(req.get_header("Authorization"), "Bearer test-c")
        self.assertEqual((status, data), (202, {"id": "r1"}))
        self.assertIsNone(vpn.NoRedirect().redirect_request(None, None, 302, "", {}, "https://example.org"))

    def test_api_timeouts_cover_synchronous_cloud_writes(self):
        api = object.__new__(vpn.API)
        api.urls, api.tokens = ["https://one.example.com/api/v1"], {"manager": "test-token"}
        api.opener = Mock()
        for method, path, timeout in (("POST", "cloud?serviceId=s1", 1500),
                                      ("POST", "cloud/r1/action", 1500),
                                      ("DELETE", "cloud/r1?type=APP", 1500),
                                      ("GET", "apps/r1", 30)):
            with self.subTest(method=method, path=path):
                response = io.BytesIO()
                response.code, response.headers = 200, {}
                api.opener.open.return_value = response
                api.call(method, f"/project/p1/{path}")
                self.assertEqual(api.opener.open.call_args.kwargs["timeout"], timeout)

    def test_change_preserves_public_form_values(self):
        drill = object.__new__(vpn.Drill)
        drill.project = "p1"
        drill.detail, drill.call, drill.running = Mock(), Mock(), Mock()
        for cloud_name in ("", "vpn-drill.example.org"):
            with self.subTest(cloud_hostname=bool(cloud_name)):
                values = {"hostname": cloud_name or "vpn.example.org", "adminEmail": "admin@example.org",
                          "networks": ["net-a", "net-b"], "signIn": "none" if cloud_name else "github"}
                if not cloud_name:
                    values.update(clientId="example-client", who="list", people=["a@example.org", "b@example.org"])
                app = {"cloudName": cloud_name, "values": values}
                drill.detail.return_value = {"resource": {"data": {"app": app}}}
                changes = {"networks": ["net-a"]} if cloud_name else {"people": ["a@example.org"]}
                self.assertIs(drill.change("r1", **changes), drill.running.return_value)
                drill.detail.assert_called_with("r1")
                drill.call.assert_called_with("POST", "/project/p1/cloud/r1/action", expected=(202,),
                                              body={"action": "SET_VALUES", "data": {"values": {**values, **changes}}})
                drill.running.assert_called_with("r1")

    def test_non_fixture_project_cannot_change_an_offer(self):
        drill = object.__new__(vpn.Drill)
        drill.project, drill.foreign = "p1", "p2"
        drill.call = Mock(return_value={"id": "p1", "name": "ordinary-project"})
        with self.assertRaises(vpn.Failure):
            drill.run("tailscale")
        drill.call.assert_called_once_with("GET", "/project/p1", role="manager")

    def test_cleanup_refuses_to_delete_reassigned_fixture(self):
        drill = object.__new__(vpn.Drill)
        drill.project = "p1"
        drill.made = {"r1": {"app": "vpn-tailscale", "name": "vpn-drill-owned", "serviceId": "s1"}}
        owned = {"id": "r1", "projectId": "p1", "type": "APP", "serviceId": "s1",
                 "data": {"app": {"name": "vpn-drill-owned", "app": "vpn-tailscale"}}}
        drill.row = Mock(return_value={**owned, "data": {"app": {"name": "someone-elses"}}})
        drill.call = Mock()
        with self.assertRaises(vpn.Failure):
            drill.remove("r1")
        drill.call.assert_not_called()
        drill.row.side_effect = [owned, None]
        drill.observe = Mock(return_value=True)
        drill.remove("r1")
        drill.call.assert_called_once_with("DELETE", "/project/p1/cloud/r1?type=APP", expected=(200, 202, 204))
        self.assertEqual(drill.made, {})

    def test_status_and_link_are_checked_without_disclosure(self):
        drill = object.__new__(vpn.Drill)
        drill.project = "p1"
        link = "https://login.tailscale.com/a/FakeTest12"
        drill.api = Mock()
        for url, headers in ((link + "?x=1", {"Cache-Control": "no-store"}), (link, {})):
            drill.api.call.return_value = (200, {"url": url}, headers)
            with self.assertRaises(vpn.Failure):
                drill.signin("r1")
        drill.api.call.return_value = (200, {"url": link}, {"Cache-Control": "no-store"})
        self.assertIsNone(drill.signin("r1"))
        with self.assertRaises(vpn.Failure):
            drill.status("r1")

    def test_probe_checks_positive_as_well_as_denied_endpoint(self):
        with socket.socket() as up, socket.socket() as down:
            for s in (up, down):
                s.bind(("127.0.0.1", 0))
            up.listen()
            positive, negative = [up.getsockname()], [down.getsockname()]
            vpn.packet_set(vpn.tcp, positive, negative)
            with self.assertRaises(vpn.Failure):
                vpn.packet_set(vpn.tcp, negative, positive)
            down.listen()
            with self.assertRaises(vpn.Failure):
                vpn.packet_set(vpn.tcp, positive, negative)

    def test_main_reports_fixed_failure_and_runs_cleanup(self):
        drill = object.__new__(vpn.Drill)
        drill.begin("example")
        drill.run = Mock(side_effect=ValueError("token-private https://login.tailscale.com/a/FakeTest12"))
        drill.cleanup = Mock(return_value=True)
        output = io.StringIO()
        with (contextlib.redirect_stdout(output), patch.object(vpn, "private_fixture", return_value={}),
              patch.object(vpn, "Drill", return_value=drill)):
            self.assertEqual(vpn.main(["tailscale", "--fixture", "ignored"]), 1)
        self.assertRegex(output.getvalue(), r"\Aexample FAIL \d+\.\ds\n\Z")
        drill.cleanup.assert_called_once()


if __name__ == "__main__":
    unittest.main()
