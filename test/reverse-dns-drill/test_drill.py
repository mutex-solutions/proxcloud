"""Check drill API setup and polling without a Proxmox lab."""

from types import SimpleNamespace
import unittest
from unittest.mock import Mock, call, patch

import drill


class DrillTests(unittest.TestCase):
    def test_server_uses_project_network_ids(self):
        d = drill.Drill.__new__(drill.Drill)
        d.dns = SimpleNamespace(name="xpt-test")
        d.service = "pve"
        d.private_networks = {"p1": "n1"}
        d.http = Mock(side_effect=[{"id": "vm", "serviceId": "pve"},
                                   {"data": {"server": {"status": "ACTIVE"}}}])
        with patch.dict(drill.os.environ, XPT_IMAGE="image", XPT_FLAVOR="flavor"):
            self.assertEqual(d.server("p1"), "vm")
        method, path, body, _ = d.http.call_args_list[0].args
        self.assertEqual((method, path, body["type"]), ("POST", "/project/p1/cloud", "SERVER"))
        self.assertEqual(body["data"]["networkIds"], ["n1"])

    def test_manual_waits_for_removal_request_after_holder_warning(self):
        d = drill.Drill.__new__(drill.Drill)
        d.a, d.b, d.vm, d.ip, d.mail = "p1", "p2", "vm", "198.51.100.7", "mail.example.org."
        d.dns, d.delete_server, d.server, d.detach = Mock(), Mock(), Mock(), Mock()
        d.attach = Mock(return_value=d.ip)
        d.state = Mock(side_effect=[{"state": "ASKED"}, {"state": "ACTIVE"}, {"warning": "previous holder"},
                                    {"current": d.mail.rstrip(".")}, {}])
        d.request_group = Mock(side_effect=[{"text": f"{d.ip} {d.mail}"}, None, None, {"requests": [d.ip]}])
        with patch.object(drill.time, "sleep"):
            d.manual()
        self.assertEqual(d.request_group.call_args_list[-2:], [call(d.ip, "REMOVE")] * 2)

    def clock(self):
        now = [0.0]
        for name, fake in (("monotonic", lambda: now[0]), ("sleep", lambda s: now.__setitem__(0, now[0] + s))):
            p = patch.object(drill.time, name, fake)
            p.start()
            self.addCleanup(p.stop)
        return now

    def test_publication_waits_for_a_late_pass_without_repeating_the_change(self):
        now = self.clock()
        d = drill.Drill.__new__(drill.Drill)
        d.a, d.ip, d.dns, d.name = "p1", "198.51.100.7", Mock(), Mock()
        d.state = lambda *_: {"state": "ACTIVE" if now[0] >= 95 else "WRITTEN"}
        d.dns.dig.side_effect = [["write.example.org."], [d.ip]]
        d.publication()
        self.assertEqual(d.name.call_count, 2)  # once with the resolver down, once after

    def test_wrong_forward_record_is_kept_until_a_late_pass_saw_it(self):
        now = self.clock()
        d = drill.Drill.__new__(drill.Drill)
        d.a, d.ip, d.console, d.networks = "p1", "198.51.100.7", False, ("n1", "n2")
        d.service, d.mail = "pve", "mail.example.org."
        d.dns, d.admin, d.name, d.switch = Mock(), Mock(return_value={"id": "dns"}), Mock(), Mock()
        d.dns.name = "xpt-test"
        set_at = []
        d.dns.a.side_effect = lambda *_: set_at.append(now[0])
        d.state = lambda *_: {"offered": True, "name": "mail.example.org", "todo": "A record",
                              "state": "ASKED" if len(set_at) == 2 else "WAITING_FORWARD"}
        d.enable()
        self.assertGreater(set_at[1] - set_at[0], 90)


if __name__ == "__main__":
    unittest.main()
