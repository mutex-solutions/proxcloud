#!/usr/bin/env python3
"""lb_http.py against a model of two API replicas, one load balancer pair and its servers. No lab and no network
beyond this machine's loopback. Run: cd test/e2e && python3 -m unittest test_lb_http.py
"""
import contextlib
import copy
import email.message
import http.server
import io
import os
import re
import shutil
import ssl
import subprocess
import tempfile
import threading
import types
import unittest
from unittest import mock

import lb_http

SECRET = "never-print-this"
SHOP, ASSETS = "shop.example.org", "assets.example.org"


def settings():
    return types.SimpleNamespace(
        project="p1", lb="lb1", vip="192.0.2.10", foreign_project="p2", shop=SHOP, assets=ASSETS, shop_cert="c1", assets_cert="c2",
        web_a="102:80", web_b="103:80", api="101:8080", token=SECRET + "-manager", reader=SECRET + "-reader",
        foreign=SECRET + "-foreign", level=12, wait=100, poll=3)


class World:
    """The balancer as the plan describes it. `fault` names one thing that it does wrong."""

    def __init__(self, fault=""):
        self.fault, self.now = fault, 0
        self.lb = {"listeners": None, "pools": None, "converged": True, "status": "ACTIVE", "ha": True, "publicIp": "192.0.2.10"}
        self.loaded = {"listeners": None, "pools": None}  # what the appliances serve
        self.offer, self.status, self.holder = "edit", "ENABLED", "201"
        self.agents, self.paused, self.late = True, False, []
        self.down, self.away, self.turn, self.writes, self.lines = set(), 0, 0, 0, []
        self.restarted, self.pasted, self.pauses = False, None, 0
        self.apps = {"201": "none", "202": "none"}  # what each appliance has loaded, by hash
        self.prints = {"c1": "aa", "c2": "bb"}
        self.cfg = settings()
        a, b = types.SimpleNamespace(call=self.replica("a")), types.SimpleNamespace(call=self.replica("b"))
        self.drill = lb_http.Drill(self.cfg, a, b, self, sleep=self.sleep, clock=lambda: self.now, out=self.print,
                                   typed=self.typed)

    def sleep(self, seconds):
        self.now += seconds
        if self.pauses:
            self.pauses -= 1
            self.paused = self.pauses > 0
        self.away = max(0, self.away - 1)
        self.late = [(polls - 1, save) for polls, save in self.late]
        for save in [save for polls, save in self.late if polls == 0]:
            save()
        self.load()

    def load(self):
        """One pass of the platform over the load balancer."""
        reachable = self.agents and not self.paused and (self.status == "ENABLED" or self.fault == "loads while suspended")
        if reachable and not (self.fault == "forgets after a restart" and self.restarted):
            self.loaded = {k: copy.deepcopy(self.lb[k]) for k in self.loaded}
            self.lb["converged"] = True
            self.apps = dict.fromkeys(self.apps, repr(self.loaded))

    def print(self, line):
        """The operator: does what a DO line asks for."""
        self.lines.append(line)
        if not line.startswith("DO "):
            return
        for text, act in {
            "Stop keepalived": lambda: setattr(self, "holder", "202"), "Start keepalived": lambda: setattr(self, "holder", "201"),
            "answer 503 on web-a": lambda: self.down.add("102"), "answer 503 on web-b": lambda: self.down.add("103"),
            "answer 503 on api": lambda: self.down.add("101"), "answer 200": self.down.clear,
            "Close the offer": lambda: setattr(self, "offer", "clear"), "Open the offer": lambda: setattr(self, "offer", "edit"),
            "Replace the content": lambda: self.prints.update(c1="cc"), "Stop API B": self.restart,
            "Suspend the project": lambda: vars(self).update(status="DISABLED", paused=True),
            "Enable the project": lambda: vars(self).update(status="ENABLED", paused=False),
            "Stop the guest agent": lambda: setattr(self, "agents", self.fault == "agents stay"),
            "Start the guest agent": lambda: vars(self).update(agents=True, paused=False), "Run a services sync": self.sync,
        }.items():
            if text in line:
                return act()
        raise AssertionError("an operator step the model does not know: " + line)

    def sync(self):
        self.load()
        if self.fault == "standby loads while suspended":
            self.apps["202"] = "other"
        if self.fault == "paused during the first sync" and sum("services sync" in line for line in self.lines) == 1:
            self.paused, self.pauses = True, 3
        ready = self.fault != "sync without the provider"
        self.pasted = [None, None, None, f'{{"data": {{"serviceId": "s1", "ready": {str(ready).lower()}}}}}\n']

    def typed(self):
        return self.pasted.pop(0) if self.pasted and self.fault != "sync not answered" else None

    def restart(self):
        self.away, self.restarted = 9, True

    # API

    def replica(self, name):
        def call(token, method, path, body=None):
            if name == "b" and 0 < self.away < 8 and not (self.fault == "only saves fail" and method == "GET"):
                raise lb_http.Unreachable
            status, data = self.answer(name, token, method, path, body)
            return status, 12, data if status == 200 else {"message": SECRET}
        return call

    def answer(self, name, token, method, path, body):
        if not token:
            return 401, None
        project, _, rest = path.removeprefix("/project/").partition("/")
        foreign = token.endswith("foreign")
        if foreign != (project == "p2"):
            return 403, None
        if not rest:
            return 200, {"id": project, "status": self.status}
        if rest == "resource-types":
            at = {"serviceId": "s1", "provider": "proxmox"}
            return 200, [{"serviceId": "s2", "provider": "kamaji"}, at if token.endswith("reader") else {**at, "lbHttpRouting": self.offer}]
        if rest == "certificates":
            return 200, [{"id": i, "dnsNames": [n], "fingerprint": self.prints[i], "places": [{"ref": "lb1", "state": "CURRENT"}]}
                         for i, n in (("c1", SHOP), ("c2", ASSETS))]
        if foreign:
            return (200 if self.fault == "foreign read" else 404), {}
        if method == "GET":
            lb = {**copy.deepcopy(self.lb), "appliances": [{"serverId": i, "haproxyHash": h} for i, h in self.apps.items()]}
            if name == "b" and self.fault == "stale replica":
                lb.update(listeners=None, pools=None)
            if self.fault == "never converged" and self.writes:
                lb["converged"] = False
            if self.fault == "other address" and self.writes:
                lb["publicIp"] = "192.0.2.11"
            return 200, {"id": "lb1", "projectId": "p1", "type": "LOAD_BALANCER", "serviceId": "s1", "data": {"loadbalancer": lb}}
        if token.endswith("reader"):
            return 403, None
        if body["action"] == "GET_HEALTH":
            if not self.agents or self.paused:
                return 200, {"appliances": [{"serverId": "201"}, {"serverId": "202"}], "result": []}
            roles = {True: {"role": "MASTER", "holdsVip": True}, False: {"role": "BACKUP"}}
            return 200, {"appliances": [{"serverId": i, **roles[i == self.holder]} for i in ("201", "202")], "result": [
                {"pool": p["name"], "serverId": m["serverId"], "status": "DOWN" if m["serverId"] in self.down else "UP"}
                for p in self.lb["pools"] or [] for m in p["members"]]}
        return self.save(body["data"]), None

    def save(self, data):
        have = {"listeners": self.lb["listeners"], "pools": self.lb["pools"]}
        want = {k: copy.deepcopy(data[k]) for k in ("listeners", "pools")}

        def rules(spec):
            return [r for x in spec["listeners"] or [] for r in x.get("rules") or []]
        for rule in rules(want):
            path = rule.get("path") or rule.get("pathPrefix") or "/"
            if "//" in path or "header" in rule or rule.get("host", "").lower() != rule.get("host", "") or \
                    rule["action"] == "forward" and "status" in rule:
                return 400
        if "expected" in data and set(data["expected"]) != {"listeners", "pools"}:
            return 400
        if self.status != "ENABLED":
            return 409
        if data.get("expected") != have and not (self.fault == "stale accepted" and "expected" in data):
            return 409
        left = iter(rules(have))
        if self.offer == "clear" and not all(r in left for r in rules(want)) and self.fault != "addition accepted":
            if self.fault != "reorder accepted" or any(r not in rules(have) for r in rules(want)):
                return 409
        for listener in want["listeners"]:
            listener["certFiles"] = ["lb-cert.pem"]
        for pool in want["pools"]:
            pool["algorithm"] = "roundrobin"
            for m in pool["members"]:
                m.update(address="10.0.0.9", stamp="t", weight=1)
        self.lb.update(want, converged=False)
        self.writes += 1
        self.load()
        if self.fault == "competing edit" and self.writes == 2:
            self.lb["pools"][0]["name"] = "theirs"
        return 200

    # Traffic

    def send(self, port, host, target, sni=None, cookie=None, verify_name=True):
        if self.paused:
            raise ConnectionRefusedError(SECRET)
        leaf = self.prints["c2" if sni == ASSETS and self.fault != "one certificate" else "c1"] if port == 443 else None
        name, path = host.split(":")[0].lower(), target.split("?")[0]
        if self.fault == "routes by sni" and sni:
            name = sni
        for listener in self.loaded["listeners"] or []:
            if listener["port"] != port:
                continue
            for rule in listener.get("rules") or []:
                prefix = rule.get("pathPrefix", "")
                below = path.startswith(prefix) if self.fault == "loose prefix" else path == prefix or path.startswith(prefix + "/")
                if rule.get("host", name) == name and rule.get("path", path) == path and (not prefix or below):
                    return (*self.act(rule, host, target, cookie), leaf)
            return (*self.pool(listener["pool"], target, cookie), leaf)
        raise ConnectionRefusedError(SECRET)

    @staticmethod
    def reply(status, body, **headers):
        out = email.message.Message()
        for k, v in headers.items():
            out[k.replace("_", "-")] = v
        return status, out, body.encode()

    def act(self, rule, host, target, cookie):
        if rule["action"] == "fixed":
            body = {403: "Forbidden", 503: "Maintenance"}[rule["status"]]
            return self.reply(rule["status"], SECRET if self.fault == "wrong body" else body, Content_Type="text/plain")
        if rule["action"] == "redirect_https":
            place = host if self.fault == "redirect to the request's host" else rule["host"]
            return self.reply(302 if self.fault == "wrong status" else 308, "", Location=f"https://{place}{target}")
        return self.pool(rule["pool"], target, cookie)

    def pool(self, name, target, cookie):
        pool = next(p for p in self.loaded["pools"] if p["name"] == name)
        up = [m["serverId"] for m in pool["members"] if m["serverId"] not in self.down]
        if not up:
            return self.reply(503, "<html>No server is available</html>", Content_Type="text/html")
        self.turn += 1
        vm = up[self.turn % len(up)]
        headers = {}
        if "sessionPersistence" in pool:
            if cookie and cookie.startswith(SECRET) and cookie[-3:] in up:
                moved = self.fault == "cookie by position" and pool["members"][0]["serverId"] != "102"
                vm = next(i for i in up if (i != cookie[-3:]) == moved)
            else:
                headers["Set_Cookie"] = f"PCLB_{name}={SECRET}-{vm}; path=/; HttpOnly; Secure"
        marker = {"101": "api", "102": "web-a", "103": "web-b"}[vm]
        return self.reply(200, f"drill {marker} {target} https\n", Content_Type="text/plain", **headers)


class Phases(unittest.TestCase):
    def run_phase(self, phase, fault=""):
        world = World(fault)
        failed = lb_http.run(world.drill, phase)
        self.assertNotIn(SECRET, "\n".join(world.lines))
        return world, failed

    def test_a_correct_site_passes_every_phase_and_is_empty_again(self):
        for phase in lb_http.PHASES:
            with self.subTest(phase):
                world, failed = self.run_phase(phase)
                self.assertEqual(failed, [])
                self.assertEqual(lb_http.plain(lb_http.lists(world.lb)), {})
                self.assertEqual(world.writes > 0, phase != "access")

    def test_a_fault_fails_the_control_that_names_it(self):
        for fault, phase, control in (
            ("stale replica", "routes", "control without rules"),
            ("never converged", "routes", "control without rules"),
            ("other address", "routes", "address: "),
            ("foreign read", "access", "the other project does not find the row"),
            ("stale accepted", "routes", "a stale baseline on the second replica"),
            ("wrong body", "routes", "the exact path before the broader prefix"),
            ("wrong status", "routes", "HTTP redirects to the configured host"),
            ("redirect to the request's host", "routes", "HTTP redirects to the configured host"),
            ("loose prefix", "routes", "/apix is not below /api"),
            ("routes by sni", "routes", "rules read Host, not SNI"),
            ("one certificate", "routes", "the second host with its own certificate"),
            ("cookie by position", "sessions", "the cookie still names its server"),
            ("addition accepted", "offer", "a closed offer takes no new rule"),
            ("reorder accepted", "offer", "a closed offer takes no other order"),
            ("agents stay", "delivery", "no appliance can take a change"),
            ("only saves fail", "delivery", "API B was never away"),
            ("loads while suspended", "suspension", "suspended: "),
            ("standby loads while suspended", "suspension", "an appliance loaded another configuration"),
            ("sync not answered", "suspension", "no answer of a services sync"),
            ("sync without the provider", "suspension", "inconclusive"),
        ):
            with self.subTest(fault):
                world, failed = self.run_phase(phase, fault)
                self.assertIn(control, failed[0])
                # The rules are gone again, whatever failed.
                self.assertEqual(lb_http.plain(lb_http.lists(world.lb)), {})

    def test_somebody_elses_edit_is_never_overwritten(self):
        world, failed = self.run_phase("routes", "competing edit")
        self.assertIn("competing edit", failed[0])
        self.assertIn("competing edit", failed[-1])
        self.assertEqual(world.lb["pools"][0]["name"], "theirs")
        self.assertEqual(world.writes, 2)

    def test_a_cluster_an_unknown_or_a_used_balancer_is_not_touched(self):
        for change, why in (({"cluster": {}}, "Kubernetes"), ({"listeners": [{"port": 80}]}, "in use"), ({"publicIp": ""}, "address"),
                            ({"ha": False}, "pair")):
            world = World()
            world.lb.update(change)
            self.assertIn(why, lb_http.run(world.drill, "routes")[0])
            self.assertEqual(world.writes, 0)
        world = World()
        del world.lb["pools"]
        self.assertIn("unknown", lb_http.run(world.drill, "routes")[0])

    def test_a_lost_answer_is_read_before_anything_is_written_again(self):
        world = World()
        call, lost = world.drill.a.call, []

        def lossy(token, method, path, body=None):
            got = call(token, method, path, body)
            if body and body["action"] == "UPDATE_CONFIG" and not lost:
                lost.append(True)
                raise lb_http.Unreachable
            return got
        world.drill.a.call = lossy
        self.assertEqual(lb_http.run(world.drill, "health"), [])
        self.assertEqual(world.writes, 2)  # the policy and the cleanup

    def test_an_equal_policy_of_somebody_else_is_not_taken_for_a_lost_save(self):
        world, other = World(), World().drill.policy()  # the same policy, from another run
        call = world.drill.a.call

        def raced(token, method, path, body=None):
            if body and body["action"] == "UPDATE_CONFIG" and not world.writes:
                world.save({"expected": body["data"]["expected"], **other})
                self.assertEqual(call(token, method, path, body)[0], 409)
                raise lb_http.Unreachable
            return call(token, method, path, body)
        world.drill.a.call = raced
        failed = lb_http.run(world.drill, "health")
        self.assertIn("competing edit", failed[0])
        self.assertIn("competing edit", failed[-1])
        self.assertEqual(world.writes, 1)
        self.assertEqual(lb_http.plain(lb_http.lists(world.lb)), lb_http.plain(other))

    def test_every_configuration_names_the_run_that_wrote_it(self):
        for phase in lb_http.PHASES:
            world = World()
            save, saved = world.save, []
            world.save = lambda data, save=save, saved=saved: saved.append(data) or save(data)
            self.assertEqual(lb_http.run(world.drill, phase), [])
            for data in saved:
                if data["pools"]:
                    self.assertIn(world.drill.mark, [p["name"] for p in data["pools"]])

    def test_a_404_can_follow_a_save(self):
        """The API answers 404 when it cannot read the row again after the save, and when there was no save."""
        for saves, number, left in ((True, 1, 0), (True, 2, 0), (False, 1, 1)):  # number 2 is the cleanup
            with self.subTest(saves=saves, number=number):
                world = World()
                call, seen = world.drill.a.call, []

                def missing(token, method, path, body=None, call=call, seen=seen, saves=saves, number=number):
                    if body and body["action"] == "UPDATE_CONFIG":
                        seen.append(body)
                        if len(seen) == number:
                            if saves:
                                call(token, method, path, body)
                            return 404, 12, None
                    return call(token, method, path, body)
                world.drill.a.call = missing
                failed = lb_http.run(world.drill, "health")
                self.assertEqual(len(failed), left)
                self.assertFalse(any("competing" in why or "uncertain" in why for why in failed))
                self.assertEqual(lb_http.plain(lb_http.lists(world.lb)), {})

    def test_a_404_after_a_save_that_had_to_be_refused_is_cleaned_up(self):
        world = World()
        call, bare = world.drill.a.call, []

        def missing(token, method, path, body=None):
            if body and body["action"] == "UPDATE_CONFIG" and "expected" not in body["data"]:
                have = {k: world.lb[k] for k in ("listeners", "pools")}
                bare.append(world.save({**body["data"], "expected": have}))
                return 404, 12, None
            return call(token, method, path, body)
        world.drill.a.call = missing
        failed = lb_http.run(world.drill, "routes")
        self.assertEqual((bare, len(failed)), ([200], 1))
        self.assertIn("status 404, expected 409", failed[0])
        self.assertEqual(lb_http.plain(lb_http.lists(world.lb)), {})

    def test_a_sync_with_an_appliance_out_of_reach_does_not_count(self):
        world, failed = self.run_phase("suspension", "paused during the first sync")
        self.assertEqual(failed, [])
        self.assertEqual(sum("Run a services sync" in line for line in world.lines), 2)

    def test_a_rollout_nobody_resumes_after_the_restart_fails_delivery(self):
        world, failed = self.run_phase("delivery", "forgets after a restart")
        self.assertIn("what was saved last is loaded", failed[0])
        self.assertTrue(any("is saved and not loaded while API B is away" in line for line in world.lines))

    def lose(self, world, number, polls, error=lb_http.Unreachable):
        """The answer of save number never comes. The save itself arrives after polls, or never with None."""
        call, saves = world.drill.a.call, []

        def lossy(token, method, path, body=None):
            if body and body["action"] == "UPDATE_CONFIG":
                saves.append(body)
                if len(saves) == number:
                    data = copy.deepcopy(body["data"])
                    if polls:
                        world.late.append((polls, lambda: world.save(data)))
                    raise error
            return call(token, method, path, body)
        world.drill.a.call = lossy

    def test_cleanup_waits_for_a_save_that_can_still_arrive(self):
        for error in (lb_http.Unreachable, KeyboardInterrupt):
            world = World()
            self.lose(world, 1, 5, error)
            self.assertEqual(len(lb_http.run(world.drill, "health")), 1)  # the lost save, not the cleanup
            self.assertEqual(world.writes, 2)  # it arrived and was removed
            self.assertEqual(lb_http.plain(lb_http.lists(world.lb)), {})

    def test_cleanup_is_uncertain_when_a_lost_save_never_shows(self):
        world = World()
        self.lose(world, 1, None)
        failed = lb_http.run(world.drill, "health")
        self.assertIn("uncertain", failed[-1])
        self.assertFalse(any("replicas and appliances are current" in line for line in world.lines))

    def test_a_late_save_against_rules_is_refused_after_the_cleanup(self):
        world = World()
        self.lose(world, 3, 5)  # expects the control without rules, which the cleanup has removed by then
        failed = lb_http.run(world.drill, "routes")
        self.assertEqual(len(failed), 1)
        for _ in range(9):
            world.sleep(3)
        self.assertEqual(lb_http.plain(lb_http.lists(world.lb)), {})
        self.assertEqual(world.writes, 2)

    def test_an_interrupt_still_cleans_up(self):
        world = World()
        world.send = mock.Mock(side_effect=KeyboardInterrupt)
        self.assertEqual(lb_http.run(world.drill, "routes"), ["interrupted"])
        self.assertEqual(lb_http.plain(lb_http.lists(world.lb)), {})

    def test_an_unexpected_error_prints_its_type_only(self):
        world = World()
        world.send = mock.Mock(side_effect=ValueError(SECRET))
        self.assertEqual(lb_http.run(world.drill, "routes"), ["ValueError"])
        self.assertNotIn(SECRET, "\n".join(world.lines))


class Recorder(http.server.BaseHTTPRequestHandler):
    seen = []

    def log_message(self, *args):
        pass

    def do_GET(self):
        Recorder.seen.append((self.path, self.headers))
        self.send_response(308)
        self.send_header("Location", "http://127.0.0.1:1/")
        self.send_header("X-Proxcloud-Api-Level", "12")
        self.send_header("Content-Length", "0")
        self.end_headers()


@contextlib.contextmanager
def serve(context=None):
    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Recorder)
    server.handle_error = lambda *args: None  # a client that refuses the certificate
    if context:
        server.socket = context.wrap_socket(server.socket, server_side=True)
    threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True).start()
    try:
        yield server.server_address[1]
    finally:
        server.shutdown()
        server.server_close()


class Wire(unittest.TestCase):
    def setUp(self):
        Recorder.seen.clear()

    def test_requests_carry_the_given_host_and_follow_no_redirect(self):
        with serve() as port:
            status, level, _ = lb_http.API(f"http://127.0.0.1:{port}/api/v1", None).call("t0ken", "GET", "/project/p1")
            self.assertEqual((status, level), (308, 12))
            with mock.patch.object(ssl.SSLContext, "load_verify_locations"):
                traffic = lb_http.Traffic("127.0.0.1", "ca.pem")
            self.assertEqual(traffic.send(port, "ShOp.example.org", "/a%2Fb?c=1", cookie="v")[0], 308)
        (path, api), (target, probe) = Recorder.seen
        self.assertEqual((path, api["Authorization"]), ("/api/v1/project/p1", "Bearer t0ken"))
        self.assertEqual((target, probe.get_all("Host"), probe["Cookie"]), ("/a%2Fb?c=1", ["ShOp.example.org"], "PCLB_web=v"))
        self.assertIsNone(probe["Authorization"])

    @unittest.skipUnless(shutil.which("openssl"), "needs openssl to make certificates")
    def test_a_certificate_must_chain_to_the_test_authority_and_hold_the_name(self):
        with tempfile.TemporaryDirectory() as tmp:
            def leaf(name):
                base = os.path.join(tmp, name)
                subprocess.run(["openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes", "-days", "2",
                                "-subj", "/CN=" + name, "-addext", "subjectAltName=DNS:" + name, "-keyout", base + ".key", "-out", base + ".pem"],
                               check=True, capture_output=True)
                context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
                context.load_cert_chain(base + ".pem", base + ".key")
                return base + ".pem", context
            (shop_pem, shop), (assets_pem, assets) = leaf(SHOP), leaf(ASSETS)
            shop.sni_callback = lambda sock, name, _: setattr(sock, "context", assets) if name == ASSETS else None
            both = os.path.join(tmp, "ca.pem")
            with open(both, "w", encoding="ascii") as out:
                for pem in (shop_pem, assets_pem):
                    with open(pem, encoding="ascii") as f:
                        out.write(f.read())
            with serve(shop) as port:
                traffic = lb_http.Traffic("127.0.0.1", both)
                one = traffic.send(port, SHOP, "/", sni=SHOP, tls=True)[3]
                two = traffic.send(port, ASSETS, "/", sni=ASSETS, tls=True)[3]
                self.assertNotEqual(one, two)
                self.assertEqual(traffic.send(port, SHOP, "/", tls=True)[3], one)
                self.assertEqual(traffic.send(port, SHOP, "/", sni="other.example.org", verify_name=False, tls=True)[3], one)
                with self.assertRaises(ssl.SSLCertVerificationError):
                    traffic.send(port, SHOP, "/", sni="other.example.org", tls=True)
                with self.assertRaises(ssl.SSLCertVerificationError):
                    lb_http.Traffic("127.0.0.1", assets_pem).send(port, SHOP, "/", tls=True)


class Settings(unittest.TestCase):
    def test_an_api_address_in_clear_text_is_refused(self):
        for base in ("http://portal.example.org/api/v1", "https://u:p@portal.example.org", "portal.example.org"):
            with self.assertRaises(SystemExit):
                lb_http.API(base, None)

    def test_a_credential_file_must_be_private(self):
        with tempfile.NamedTemporaryFile("w", encoding="ascii") as f, mock.patch.dict(os.environ, {"E2E_LB_TOKEN_FILE": f.name}):
            f.write(SECRET + "\n")
            f.flush()
            self.assertEqual(lb_http.credential("E2E_LB_TOKEN"), SECRET)
            os.chmod(f.name, 0o644)
            with self.assertRaises(SystemExit) as e:
                lb_http.credential("E2E_LB_TOKEN")
            self.assertNotIn(SECRET, str(e.exception))

    def test_a_missing_setting_stops_before_any_request(self):
        with mock.patch.dict(os.environ, {}, clear=True), self.assertRaisesRegex(SystemExit, "E2E_LB_DISPOSABLE_PROJECT"):
            lb_http.main(["routes"])
        with self.assertRaisesRegex(SystemExit, "usage"), contextlib.redirect_stdout(io.StringIO()):
            lb_http.main([])

    def test_the_runbook_names_every_setting_and_phase(self):
        here = os.path.dirname(os.path.abspath(__file__))
        with open(os.path.join(here, "lb_http.md"), encoding="utf-8") as f:
            text = f.read()
        with open(os.path.join(here, "lb_http.py"), encoding="utf-8") as f:
            code = f.read()
        names = {"E2E_LB_" + n for n in re.findall(r'need\("([A-Z_]+)"', code)} | set(re.findall(r'"(E2E_LB_[A-Z_]*[A-Z])"', code))
        self.assertGreater(len(names), 15)
        for name in names | {f"lb_http.py {p}" for p in lb_http.PHASES}:
            self.assertIn(name, text)


if __name__ == "__main__":
    unittest.main()
