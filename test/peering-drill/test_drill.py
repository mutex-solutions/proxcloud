"""The parts of the drill that need no lab: python3 -m unittest discover -s test/peering-drill"""
import contextlib
import copy
import errno
import http.server
import io
import json
import os
import pathlib
import re
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from unittest import mock

HERE = pathlib.Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import drill  # noqa: E402
import guest  # noqa: E402
import lab as lab_module  # noqa: E402
from lab import Answer, Failed, Lab, Unrun, load_config, until  # noqa: E402

CALL = Lab.call
README = (HERE / "README.md").read_text()
CONFIG = json.loads(re.search(r"```json\n(.*?)```", README, re.S)[1])  # the example is the test's config, so it stays right


def written(config):
    f = tempfile.NamedTemporaryFile("w", suffix=".json", delete=False)
    with f:
        json.dump(config, f)
    return f.name


def point(run, id="4", part="same"):
    return drill.Point(id, True, part, "what", "control", run)


class Portal:
    """As much of the API as the start and the end of a run need. writes has each request that is not a read."""

    def __init__(self):
        self.projects = {"foreign": {"id": "foreign", "name": "shop", "status": "ENABLED"},
                         "earlier": {"id": "earlier", "name": "peerdrill-000000-a", "status": "ENABLED"}}
        self.live, self.enabled, self.gateway, self.writes, self.broken, self.lost = 0, False, None, [], "", ""
        self.peerings = {}  # {ID: [its project, status]}
        self.twins = []     # the organizations in which somebody else makes a project of the same name at the same moment

    def call(self, method, path, body=None, who=None, replica=0, service=None):
        got = self.answer(method, path, body)
        if self.lost and method != "GET" and self.lost in path:
            self.lost = ""
            raise Unrun("the answer was lost")
        return got

    def answer(self, method, path, body):
        if method != "GET":
            self.writes.append((method, path))
        if self.broken and self.broken in path:
            return Answer(500, {}, "broken")
        if path == "/admin/project" and method == "POST":
            row = {"id": f"new{len(self.projects)}", "name": body["projectName"], "organizationId": body["organizationId"], "status": "ENABLED"}
            self.projects[row["id"]] = row
            for i, organization in enumerate(self.twins):
                self.projects[f"twin{i}"] = {**row, "id": f"twin{i}", "organizationId": organization}
            return Answer(200, row, "")
        if path == "/admin/project":
            return Answer(200, list(self.projects.values()), "")
        if found := re.fullmatch(r"/project/(\w+)/network-peerings(?:/(\w+))?", path):
            if method == "DELETE":
                self.peerings[found[2]][1] = "removing"
                return Answer(202, {}, "")
            here = {"serviceId": "SERVICE-1"}
            return Answer(200, {"items": [{"id": i, "status": at, "sameLocation": True, "local": here, "peer": here} for i, (p, at) in self.peerings.items() if p == found[1]]}, "")
        if path.endswith("/access-tokens"):
            return Answer(200, {"token": "pct_" + "b" * 40}, "")
        if path.startswith("/admin/project/external-services/"):
            return Answer(200, list(self.projects.values()), "")
        if found := re.fullmatch(r"/admin/project/(\w+)(/now)?", path):
            row = self.projects[found[1]]
            if method == "DELETE":
                row["status"] = "DELETED"
            return Answer(200, row, "")
        if "/peering" in path:
            live = self.live + sum(at != "removing" for _, at in self.peerings.values())
            if (body or {}).get("enabled") is False and live:
                return Answer(409, {}, "live")
            self.enabled = (body or {}).get("enabled", self.enabled) and not path.endswith("/drain")
            self.gateway = (body or {}).get("gateway", self.gateway)
            return Answer(200, {"enabled": self.enabled, "gateway": self.gateway, "livePeerings": live, "tunnelConnections": 0, "drained": not self.enabled and not live}, "")
        return Answer(200, {}, "")


class Case(unittest.TestCase):
    def setUp(self):
        self.portal, self.out = Portal(), io.StringIO()
        for what in (mock.patch.object(Lab, "call", lambda lab, *a, **kw: self.portal.call(*a, **kw)),
                     mock.patch.object(Lab, "session", lambda lab, who="person": "session"),
                     mock.patch.object(time, "sleep"), contextlib.redirect_stdout(self.out)):
            what.__enter__()
            self.addCleanup(what.__exit__, None, None, None)
        self.lab = Lab(copy.deepcopy(CONFIG))


class Config(unittest.TestCase):
    def load(self, change, part="all"):
        config = copy.deepcopy(CONFIG)
        change(config)
        path = written(config)
        self.addCleanup(os.remove, path)
        return load_config(path, part)

    def refused(self, text, change, part="all"):
        with self.assertRaises(SystemExit) as e:
            self.load(change, part)
        self.assertIn(text, str(e.exception))

    def test_the_example_of_the_readme(self):
        for part in ("same", "sites", "all"):
            self.assertEqual(len(self.load(lambda c: None, part)["sites"]), 3)
        self.assertEqual(set(CONFIG["hooks"]), set(lab_module.HOOKS))

    def test_what_is_missing_is_named(self):
        self.refused("operator_key", lambda c: c.pop("operator_key"))
        self.refused("person.refresh_token", lambda c: c["person"].pop("refresh_token"))
        self.refused("customers.C.user_id", lambda c: c["customers"].pop("C"))
        self.refused("sign_in.token_url", lambda c: c.pop("sign_in"))
        self.refused("sites[1].closed", lambda c: c["sites"][1].pop("closed"))
        self.refused("sites[0].gateway", lambda c: c["sites"][0].pop("gateway"))
        self.load(lambda c: c["sites"][0].pop("gateway"), "same")

    def test_what_does_not_fit_is_refused(self):
        self.refused("two replicas", lambda c: c["api"].pop())
        self.refused("--part same", lambda c: c.update(sites=c["sites"][:1]))
        self.load(lambda c: c.update(sites=c["sites"][:1]), "same")
        self.refused("https", lambda c: c["api"].__setitem__(1, "http://portal-2.example.com/api/v1"))
        self.refused("https", lambda c: c["sign_in"].update(token_url="http://login.example.com/token"))
        self.refused("four people", lambda c: c["customers"]["C"].update(user_id="USER-A"))
        self.refused("an organization each", lambda c: c["customers"]["C"].update(organization="ORGANIZATION-B"))
        self.refused("blok", lambda c: c["hooks"].update(blok=["true"]))


class Table(unittest.TestCase):
    def test_every_point_of_the_drill(self):
        ids = [p.id for p in drill.POINTS]
        self.assertEqual(len(ids), len(set(ids)))
        self.assertEqual({int(re.match(r"\d+", i)[0]) for i in ids}, set(range(1, 25)))
        self.assertLessEqual({"3a", "3b", "3c", "6a", "6b"}, set(ids))
        gates = {int(re.match(r"\d+", p.id)[0]) for p in drill.POINTS if p.release}
        self.assertLessEqual({1, 4, 8, 11, 12, 13, 14, 15, 18, 19, 20, 23, 24}, gates)

    def test_each_has_a_control_or_says_why_not(self):
        for p in drill.POINTS:
            self.assertTrue(re.fullmatch(r"none: .{20,}", p.control) or len(p.control) > 10 and not p.control.startswith("none"), p.id)

    def test_the_readme_has_the_same_points(self):
        rows = re.findall(r"^\| (\d[\w-]*)( R)? \|", README.split("## The points")[1], re.M)
        self.assertEqual({(i, bool(r)) for i, r in rows}, {(p.id, p.release) for p in drill.POINTS})

    def test_the_readme_names_the_points_that_need_the_providers_alone(self):
        named = re.search(r"Points ([\w, -]+?) change or drain", README)[1]
        self.assertEqual(named.split(", "), sorted((p.id for p in drill.POINTS if p.alone), key=lambda i: (int(i.split("-")[0]), i)))

    def test_parts(self):
        same = [p.id for p in drill.chosen("same")]
        self.assertEqual(same, ["1", "2", "3a", "3c", "4", "5", "6a", "6b", "7", "8", "9", "10", "11", "12", "13"])
        self.assertEqual([p.id for p in drill.chosen("sites")], [p.id for p in drill.POINTS if p.id not in same])
        self.assertEqual([p.id for p in drill.chosen("all", "8,4")], ["4", "8"])
        with self.assertRaises(SystemExit):
            drill.chosen("same", "14")


class Run(Case):
    def test_all_pass(self):
        self.assertEqual(drill.run(self.lab, [point(lambda lab: lab.project("A"))]), 0)
        self.assertIn("1 of 1 points passed", self.out.getvalue())

    def test_a_point_that_fails_or_cannot_run_is_a_failed_point(self):
        for error, text in ((Failed("it is open"), "failed: it is open"), (Unrun("no ssh"), "could not run: no ssh"), (KeyError("x"), "KeyError")):
            after = mock.Mock()
            self.assertEqual(drill.run(Lab(copy.deepcopy(CONFIG)), [point(mock.Mock(side_effect=error)), point(after, "5")]), 1)
            self.assertIn(text, self.out.getvalue())
            self.assertTrue(after.called)
        self.assertEqual(drill.run(self.lab, []), 1)

    def test_an_exception_still_removes_what_the_run_made_and_only_that(self):
        def work(lab):
            lab.project("A")
            lab.project("B")
            raise KeyboardInterrupt
        with self.assertRaises(KeyboardInterrupt):
            drill.run(self.lab, [point(work)])
        rows = self.portal.projects.values()
        self.assertEqual([r["status"] for r in rows if r["id"].startswith("new")], ["DELETED", "DELETED"])
        self.assertEqual([r["status"] for r in rows if not r["id"].startswith("new")], ["ENABLED", "ENABLED"])
        self.assertFalse(self.portal.enabled)

    def test_the_clean_up_ends_its_own_connections_only(self):
        for foreign in (0, 1):
            with self.subTest(foreign=foreign):
                portal, self.portal = self.portal, Portal()
                del portal
                self.portal.live, self.portal.peerings = foreign, {"theirs": ["foreign", "removing"]}

                def work(lab):
                    self.portal.peerings["ours"] = [lab.project("A")["id"], "connected"]
                with mock.patch.object(lab_module.time, "monotonic", side_effect=iter(range(0, 10**7, 100)).__next__):
                    self.assertEqual(drill.run(Lab(copy.deepcopy(CONFIG)), [point(work)]), foreign)
                self.assertEqual(self.portal.peerings["ours"][1], "removing")
                self.assertFalse([w for w in self.portal.writes if w[1].endswith("/drain") or "theirs" in w[1]])
                self.assertEqual(self.portal.enabled, bool(foreign))  # off would be refused, and it is told
        self.assertIn("LEFT the switch of SERVICE-1", self.out.getvalue())

    def test_a_switch_that_was_on_stays_on(self):
        self.portal.enabled = True
        self.assertEqual(drill.run(self.lab, [point(lambda lab: lab.switch(lab.sites[0]))]), 0)
        self.assertTrue(self.portal.enabled)

    def test_a_project_whose_answer_was_lost_is_removed(self):
        self.portal.lost = "/admin/project"
        self.assertEqual(drill.run(self.lab, [point(lambda lab: lab.project("A"))]), 1)
        self.assertEqual({r["id"]: r["status"] for r in self.portal.projects.values()}, {"foreign": "ENABLED", "earlier": "ENABLED", "new2": "DELETED"})
        self.assertNotIn("LEFT", self.out.getvalue())

    def test_a_project_of_the_same_name_is_not_the_drills(self):
        """Somebody else's, in another organization or in the same one, with an answer and without."""
        for organization, lost, ours in (("ORGANIZATION-X", "", "DELETED"), ("ORGANIZATION-X", "/admin/project", "DELETED"),
                                         ("ORGANIZATION-A", "", "DELETED"), ("ORGANIZATION-A", "/admin/project", "ENABLED")):
            with self.subTest(organization=organization, lost=lost):
                self.portal = Portal()
                self.portal.twins, self.portal.lost = [organization], lost
                unclear = ours == "ENABLED"
                self.out.truncate(0)
                self.assertEqual(drill.run(Lab(copy.deepcopy(CONFIG)), [point(lambda lab: lab.project("A"))]), int(bool(lost)))
                self.assertEqual({r["id"]: r["status"] for r in self.portal.projects.values()}, {"foreign": "ENABLED", "earlier": "ENABLED", "new2": ours, "twin0": "ENABLED"})
                self.assertEqual("LEFT" in self.out.getvalue(), unclear)
                self.assertEqual("more than one project fits" in self.out.getvalue() and "(new2, twin0)" in self.out.getvalue(), unclear)

    def test_a_project_that_was_there_before_is_not_a_lost_one(self):
        self.portal.projects["old"] = {"id": "old", "name": f"{self.lab.run}-a-0000", "organizationId": "ORGANIZATION-A", "status": "ENABLED"}
        with mock.patch.object(lab_module.secrets, "token_hex", return_value="0000"):
            self.portal.lost = "/admin/project"
            self.assertEqual(drill.run(self.lab, [point(lambda lab: lab.project("A"))]), 1)
        self.assertEqual((self.portal.projects["old"]["status"], self.portal.projects["new3"]["status"]), ("ENABLED", "DELETED"))

    def test_a_second_try_does_not_hide_the_lost_one(self):
        self.portal.lost = "/admin/project"
        self.assertEqual(drill.run(self.lab, [point(lambda lab: lab.project("A")), point(lambda lab: lab.project("A"), "5")]), 1)
        self.assertEqual([self.portal.projects[i]["status"] for i in ("new2", "new3")], ["DELETED", "DELETED"])
        self.assertNotIn("LEFT", self.out.getvalue())

    def test_a_point_without_all_of_its_hooks_changes_nothing(self):
        """Through the whole run, which switches peering on before most points."""
        used = {"1": ("old", "new"), "9": ("stop_replica", "start_replica"), "12": ("old", "new", "sql"), "17": ("block", "unblock"),
                "21": ("nat_one", "nat_both", "nat_off"), "22": ("site2_off", "site2_on"), "23": ("sql",)}
        self.assertEqual({h for hooks in used.values() for h in hooks}, set(lab_module.HOOKS))
        self.portal.projects.clear()  # nobody else is there, so nothing but the hook is in the way
        for p in drill.POINTS:
            for name in used.get(p.id, ()):
                lab = Lab(copy.deepcopy(CONFIG))
                del lab.config["hooks"][name]
                self.out.truncate(0)
                with self.subTest(p.id, missing=name), mock.patch.object(lab_module.subprocess, "run") as command, \
                        mock.patch.object(lab_module.time, "monotonic", side_effect=iter(range(0, 10**7, 100)).__next__):
                    self.assertEqual(drill.run(lab, [p]), 1)
                    self.assertIn(f"could not run: the config has no hook {name}\n", self.out.getvalue())
                    self.assertEqual((command.call_args_list, self.portal.writes), ([], []))

    def test_the_servers_of_the_second_cluster_run_again_after_it_was_off(self):
        """Point 23 needs a1x, which was made before point 22 and does not start with its node."""
        here, there = self.lab.sites[:2]
        self.portal.projects["g"] = {"id": "g"}
        for i, name in enumerate(("a1", "a1x", "b1x")):
            site = there if name.endswith("x") else here
            net = {"name": name, "id": name, "cidr": f"198.51.100.{16 * i}/28", "project": {"id": name}, "site": site}
            self.lab.nets[name] = net
            self.lab.servers[name] = {"net": net, "vmid": 100 + i, "node": list(site["nodes"])[0], "addr": f"198.51.100.{16 * i + 1}"}
        self.lab.nets["g1"] = {**self.lab.nets["a1"], "name": "g1", "project": {"id": "g"}}
        up, started = {100, 101, 102}, []

        def hook(lab, name, stdin=None):
            if name == "site2_off":
                up.intersection_update({100})

        def ssh(lab, site, node, command, **_):
            vmid = int(re.search(r"qm start (\d+)", command)[1])
            self.assertEqual((site, node), (there, "pve3"))
            started.append(vmid)
            up.add(vmid)
            return "status: running"

        def guest_(lab, x, *args, **_):
            x = x if isinstance(x, dict) else lab.servers[x]
            target = next((v for v in lab.servers.values() if v["addr"] == args[1]), x)
            return {"ok": {x["vmid"], target["vmid"]} <= up, "seen": x["addr"]}
        fakes = {"hook": hook, "ssh": ssh, "guest": guest_, "deleted": lambda lab, p: True, "row": lambda lab, *_: {"status": "removing"}, "joins": lambda lab, *_: [],
                 **{name: lambda lab, *_, **kw: None for name in ("tunnel", "tunnel_is", "link", "allow", "end", "gone")}}
        with contextlib.ExitStack() as stack:
            for name, fake in fakes.items():
                stack.enter_context(mock.patch.object(Lab, name, fake))
            stack.enter_context(mock.patch.object(lab_module.time, "monotonic", side_effect=iter(range(0, 10**7, 10)).__next__))
            drill.second_off(self.lab)
            self.assertEqual(started, [101, 102])
            drill.far(self.lab)

    def test_the_range_of_a_deleted_project_counts_for_its_new_owner(self):
        """Point 12 behind point 11, where F has the range that was E's."""
        for joined in (False, True):
            self.portal, lab, rules = Portal(), Lab(copy.deepcopy(CONFIG)), []
            free = (f"198.51.100.{i}/28" for i in range(0, 256, 16))

            def net(lab, name, cidr=None):
                if name not in lab.nets:
                    lab.nets[name] = {"name": name, "id": name, "vnet": name, "cidr": cidr or next(free), "project": lab.project(name[0].upper()), "site": lab.sites[0]}
                return lab.nets[name]
            with contextlib.ExitStack() as stack:
                for name, fake in (("net", net), ("rules", lambda lab, site: rules), ("sync_held", lambda lab: contextlib.nullcontext()), ("pod_reaches", lambda lab, *_: False),
                                   ("peerings", lambda lab, *_: Answer(200, {"items": []}, "")),
                                   *((name, lambda lab, *_, **kw: "") for name in ("link", "ssh", "hook", "opens", "shut", "at", "cluster", "drain", "switch", "answers"))):
                    stack.enter_context(mock.patch.object(Lab, name, fake))
                drill.deleted_project(lab)
                self.assertEqual(self.portal.projects[lab.projects["E"]["id"]]["status"], "DELETED")  # still known to the clean-up
                lab.net("a8")
                f, a = lab.nets["f1"]["cidr"], lab.nets["a1"]["cidr"]
                rules += [{"type": "forward", "action": "ACCEPT", "enable": 1, "source": s, "dest": f} for s in ([f, a] if joined else [f])]
                with self.subTest(joined=joined), self.assertRaisesRegex(Failed, "no rule joins projects") if joined else contextlib.nullcontext():
                    drill.going_back(lab)

    def test_a_list_that_cannot_be_read_is_told(self):
        def work(lab):
            self.portal.lost = "/admin/project"
            try:
                lab.project("A")
            finally:
                self.portal.broken = "/admin/project"
        self.assertEqual(drill.run(self.lab, [point(work)]), 1)
        self.assertIn("LEFT projects whose request had no answer", self.out.getvalue())

    def test_a_gateway_whose_answer_was_lost_is_given_up(self):
        def work(lab):
            self.portal.lost = "/peering"
            lab.set_gateway(lab.sites[0])
        with mock.patch.object(Lab, "ssh", side_effect=AssertionError("no command ran, so the node has nothing")):
            self.assertEqual(drill.run(self.lab, [point(work)]), 1)
        self.assertIsNone(self.portal.gateway)
        self.assertNotIn("LEFT", self.out.getvalue())

    def test_a_gateway_of_somebody_else_stays(self):
        self.portal.gateway = {"node": "pve1", "address": "198.18.1.11", "port": 51820, "draining": True}
        for work in (lambda lab: lab.command(lab.sites[0]), lambda lab: lab.remove_tunnel(lab.sites[0]), lambda lab: lab.set_gateway(lab.sites[0]), drill.staged_tunnel):
            self.portal.writes.clear()
            self.assertEqual(drill.run(self.lab, [point(work)]), 1)
            self.assertIn("could not run", self.out.getvalue())
            self.assertFalse([w for w in self.portal.writes if w != ("PUT", "/admin/service/SERVICE-1/peering") and w != ("PUT", "/admin/service/SERVICE-2/peering")])
            self.assertEqual(self.portal.gateway, {"node": "pve1", "address": "198.18.1.11", "port": 51820, "draining": True})

    def test_what_is_left_of_a_tunnel_is_told_and_tried_again(self):
        """The commands that take it away can fail, so the node is looked at behind them."""
        site = self.lab.sites[0]

        def work(lab):
            lab.set_gateway(site)
            lab.commanded.add(site["service"])
        with mock.patch.object(Lab, "ssh", return_value=""), mock.patch.object(Lab, "pve", return_value=[]), \
                mock.patch.object(Lab, "remains", side_effect=["table inet proxcloud_peering", ""]):
            self.assertEqual(drill.run(self.lab, [point(work)]), 1)
            self.assertIn("LEFT the tunnel of SERVICE-1: nothing of the tunnel is left at SERVICE-1: table inet", self.out.getvalue())
            self.assertEqual((self.lab.gateways_made, self.lab.commanded), ([site], {"SERVICE-1"}))
            self.lab.remove_tunnel(site)
            self.assertEqual((self.lab.gateways_made, self.lab.commanded), ([], set()))

    def test_the_switch_is_as_before_after_a_drain_and_a_direct_change(self):
        self.portal.projects.clear()
        for work in (lambda lab: (lab.drain(lab.sites[:1]), lab.switch(lab.sites[0], False)),
                     lambda lab: (lab.peering(lab.sites[0], "PUT", body={"enabled": False}), lab.switch(lab.sites[0], False))):
            self.portal.enabled = True
            self.assertEqual(drill.run(Lab(copy.deepcopy(CONFIG)), [point(work)]), 0)
            self.assertTrue(self.portal.enabled)

    def test_what_a_point_could_not_put_back_is_tried_again(self):
        undo = mock.Mock(side_effect=[Unrun("no ssh"), None])

        def work(lab):
            with lab.restored("the pool", undo):
                raise Failed("x")
        self.assertEqual(drill.run(self.lab, [point(work)]), 1)
        self.assertEqual(undo.call_count, 2)
        self.assertNotIn("LEFT", self.out.getvalue())
        self.assertEqual(drill.run(self.lab, [point(mock.Mock(side_effect=lambda lab: lab.owed.update(x=mock.Mock(side_effect=Unrun("y")))))]), 1)
        self.assertIn("LEFT x: y", self.out.getvalue())

    def test_both_scopes_of_a_drain(self):
        self.lab.drain(self.lab.sites[:2], "locations")  # no connection uses the tunnel, so it ends nobody's
        for scope, tunnel in (("all", 0), ("locations", 1)):
            self.portal.writes.clear()
            with mock.patch.object(Lab, "view", return_value={"enabled": True, "gateway": None, "livePeerings": 1, "tunnelConnections": tunnel}), self.assertRaises(Unrun):
                self.lab.drain(self.lab.sites[:1], scope)
            self.assertEqual(self.portal.writes, [])
        self.portal.projects.clear()
        self.lab.drain(self.lab.sites[:2], "all")
        with mock.patch.object(Lab, "view", return_value={"gateway": None, "livePeerings": 0, "drained": True, "tunnelConnections": 1}), self.assertRaises(Failed):
            self.lab.drain(self.lab.sites[:1], "locations", wait=0)

    def test_a_point_that_needs_the_providers_alone(self):
        run = mock.Mock()
        alone = point(run)._replace(alone=True)
        self.assertEqual(drill.run(self.lab, [alone]), 1)
        self.assertIn("could not run: this needs the providers for itself", self.out.getvalue())
        del self.portal.projects["foreign"]
        self.assertEqual(drill.run(self.lab, [alone]), 1)  # another run has the same prefix, and its connections are not ours
        self.assertFalse(run.called)
        del self.portal.projects["earlier"]
        self.assertEqual(drill.run(self.lab, [alone]), 0)

    def test_the_connection_of_another_run_is_seen_beside_projects_of_its_own(self):
        del self.portal.projects["foreign"]
        self.portal.peerings["theirs"] = ["earlier", "connected"]
        self.lab.project("A")
        found = self.lab.refuse_foreign(self.lab.sites[:1])
        self.assertEqual(found, ["SERVICE-1 has 1 live peerings", "SERVICE-1 has 1 projects that are not this run's"])
        del self.portal.projects["earlier"]
        self.portal.lost = "/admin/project"  # a project without an answer is this run's too
        with self.assertRaises(Unrun):
            self.lab.project("B")
        self.lab.alone(self.lab.sites[:1])
        self.assertNotEqual(self.lab.run, Lab(copy.deepcopy(CONFIG)).run)

    def test_half_a_project_is_removed_too(self):
        self.portal.broken = "/quota"
        self.assertEqual(drill.run(self.lab, [point(lambda lab: lab.project("A"))]), 1)
        self.assertEqual(self.portal.projects["new2"]["status"], "DELETED")

    def test_a_project_with_another_name_stays_and_is_told(self):
        def work(lab):
            self.portal.projects[lab.project("A")["id"]]["name"] = "taken over"
        with mock.patch.object(lab_module, "until"):
            self.assertEqual(drill.run(self.lab, [point(work)]), 1)
        self.assertEqual(self.portal.projects["new2"]["status"], "ENABLED")
        self.assertIn("LEFT project A", self.out.getvalue())

    def test_no_secret_in_the_output(self):
        secrets = [*CONFIG["operator_key"].split("."), CONFIG["person"]["access_token"], CONFIG["person"]["refresh_token"], CONFIG["customers"]["C"]["refresh_token"], "pct_" + "b" * 40]

        def work(lab):
            lab.project("A")
            raise Failed("answer: " + " ".join(secrets))
        drill.run(self.lab, [point(work)])
        self.assertIn("answer: ***", self.out.getvalue())
        for secret in secrets:
            self.assertNotIn(secret, self.out.getvalue())


class Start(Case):
    def main(self, *args):
        path = written(CONFIG)
        self.addCleanup(os.remove, path)
        self.portal.writes.clear()
        with mock.patch.object(drill, "run", return_value=0) as run:
            return drill.main(["--config", path, "--part", "same", *args]), run.called

    def test_it_refuses_a_provider_that_is_in_use(self):
        self.assertEqual(self.main(), (2, False))
        self.assertIn("2 projects that are not this run's", self.out.getvalue())
        self.assertEqual(self.main("--lab"), (0, True))
        del self.portal.projects["foreign"]
        self.assertEqual(self.main(), (2, False))
        del self.portal.projects["earlier"]
        self.assertEqual(self.main(), (0, True))
        self.portal.live = 1
        self.assertEqual(self.main(), (2, False))
        self.assertEqual(self.portal.writes, [])

    def test_it_refuses_when_it_cannot_look(self):
        self.portal.broken = "/external-services/"
        self.assertEqual(self.main(), (2, False))


def real(lab):
    """A lab of mocks that puts things back as the real one does."""
    lab.owed = {}
    lab.restored = lambda what, undo: Lab.restored(lab, what, undo)
    return lab


class Undo(unittest.TestCase):
    """A step that fails in the middle of a point does not leave the lab changed."""

    def test_hooks(self):
        for run, change, undo in ((drill.switched_off, "old", "new"), (drill.going_back, "old", "new"), (drill.races, "stop_replica", "start_replica"),
                                  (drill.blocked, "block", "unblock"), (drill.nat, "nat_one", "nat_off"), (drill.nat, "nat_both", "nat_off"),
                                  (drill.second_off, "site2_off", "site2_on")):
            with self.subTest(change), mock.patch.object(drill, "until"), mock.patch.object(drill, "need"), \
                    mock.patch.object(drill, "together", return_value=[Answer(200, {}, "")] * 2):
                lab = mock.MagicMock()
                lab.pool.return_value = "198.51.100.0/24"
                lab.hook.side_effect = lambda name, **_: (_ for _ in ()).throw(Unrun(name)) if name == change else ""
                with self.assertRaises(Unrun):
                    run(lab)
                self.assertEqual(lab.hook.call_args_list[-1], mock.call(undo))

    def test_what_breaks_the_rules(self):
        for what, how, undo, undone in drill.breaks(None, {"nodes": {"n1": "n1"}}, {"vmid": 101})[1]:
            lab = real(mock.MagicMock())
            with self.subTest(what), self.assertRaises(Failed):
                with drill.broken(lab, "site", "n1", how, undo, undone):
                    raise Failed
            self.assertEqual([c.args[2] for c in lab.ssh.call_args_list], [undone, how, undo, undone])
            lab = real(mock.MagicMock())
            lab.ssh.side_effect = Unrun("it is so already")
            with self.assertRaises(Unrun), drill.broken(lab, "site", "n1", how, undo, undone):
                pass
            self.assertEqual(lab.ssh.call_count, 1)

    def test_a_timer_that_was_stopped_stays_so(self):
        lab, asked = real(mock.MagicMock()), []

        def ssh(site, node, command):
            asked.append((node, command.split()[1]))
            if asked[-1][1] == "stop":  # a pass that runs already is waited for
                self.assertIn("; systemctl start proxcloud-snat-cleanup.service", command)
            return "active\n" if node == "n1" else "inactive\n"
        lab.ssh.side_effect = ssh
        with self.assertRaises(Failed), drill.timers_off(lab, [("here", "n1"), ("here", "n2")]):
            raise Failed
        self.assertEqual(asked, [("n1", "is-active"), ("n1", "stop"), ("n2", "is-active"), ("n1", "start")])

    def test_a_route_that_was_there_stays(self):
        lab, asked = real(mock.MagicMock()), []

        def ssh(site, node, command, **_):
            asked.append(command)
            if command.startswith("ip route add"):
                raise Unrun("RTNETLINK answers: File exists")
            return "default via 192.0.2.1 dev vmbr0"
        lab.ssh.side_effect = ssh
        lab.sites, lab.pool.return_value, lab.at.return_value = ["here", "there"], "198.51.100.0/24", "198.51.100.9"
        lab.vm.return_value, lab.gateway.return_value, lab.outward.return_value = {"node": "n2"}, "n1", []
        with self.assertRaises(Unrun):
            drill.guard(lab)
        self.assertIn("ip -4 route flush table main proto 213;", asked[-1])
        self.assertFalse([c for c in asked if "route del" in c])


class Order(unittest.TestCase):
    """What has to come before what, so that a closed door proves the rule that the point is about."""

    def calls(self, run):
        lab = mock.MagicMock()
        lab.sites = [{"service": "S1"}, {"service": "S2"}]
        lab.view.return_value, lab.remains.return_value = {"gateway": None}, ""
        lab.set_gateway.return_value = Answer(200, {}, "")
        names = ("busy_network", "ending", "path", "no_transit", "far", "edited_default")
        with contextlib.ExitStack() as stack:
            for name in names:
                stack.enter_context(mock.patch.object(drill, name, mock.MagicMock()))
            run(lab)
        return [(c[0], *c[1]) for c in lab.method_calls]

    def test_the_groups_are_open_before_the_tunnel_comes_up(self):
        calls, pair = self.calls(drill.staged_tunnel), ("a13", "a13x")
        order = [calls.index(c) for c in (("allow", *pair), ("allow", *pair[::-1]), ("shut", *pair), ("shut", *pair[::-1]), ("link", *pair), ("opens", *pair), ("opens", *pair[::-1]))]
        self.assertEqual(order, sorted(order))
        self.assertLess(order[1], next(i for i, c in enumerate(calls) if c[0] == "commands"))
        # One tunnel for both: it is complete before the closed probes, and nobody sets it up again before the open ones.
        ready = [i for i, c in enumerate(calls) if c[0] in ("tunnel_is", "carries")]
        self.assertEqual(len(ready), 3)
        self.assertLess(max(ready), order[2])
        self.assertFalse({c[0] for c in calls[min(ready):]} & {"tunnel", "command", "commands", "apply", "touch", "set_gateway"})

    def test_a_clean_up_that_failed_or_ended_something_is_no_proof(self):
        for result, text in (((1, []), "ended with 1"), ((0, ["-D --orig-src 198.51.100.0/28 --src-nat"]), "ends no connection"), ((0, []), None)):
            lab, passed = mock.MagicMock(), threading.Event()
            lab.sites = [{"service": "S1", "nodes": {"n1": "n1"}}]
            lab.view.return_value, lab.rules.return_value, lab.age.return_value = {"enabled": False}, [], 0
            lab.peerings.return_value = lab.ask.return_value = Answer(404, {}, "")
            lab.cleanup_pass.side_effect = lambda site, node: passed.set() or result
            lab.touch.side_effect = lambda net: passed.wait(10)
            with self.subTest(result), self.assertRaisesRegex(Failed, text) if text else contextlib.nullcontext():
                drill.switched_off(lab)

    def test_the_timer_rests_while_the_drill_runs_the_clean_up(self):
        lab, passed, timer = real(mock.MagicMock()), threading.Event(), ["active"]
        lab.sites = [{"service": "S1", "nodes": {"n1": "n1"}}]
        lab.view.return_value, lab.rules.return_value, lab.age.return_value = {"enabled": False}, [], 0
        lab.peerings.return_value = lab.ask.return_value = Answer(404, {}, "")

        def ssh(site, node, command):
            if (verb := command.split()[1]) != "is-active":
                timer.append({"stop": "inactive", "start": "active"}[verb])
            return timer[-1]

        def cleanup_pass(site, node):
            passed.set()
            self.assertEqual(timer[-1], "inactive")
            return 0, []
        lab.ssh.side_effect, lab.cleanup_pass.side_effect = ssh, cleanup_pass
        lab.touch.side_effect = lambda net: passed.wait(10)
        drill.switched_off(lab)
        self.assertTrue(passed.is_set())
        self.assertEqual(timer, ["active", "inactive", "active"])

    def test_the_unchanged_group_is_looked_at_for_one_project_and_for_two(self):
        calls = self.calls(drill.two_sites)
        for x, y in (("a1", "a1x"), ("a1", "b1x")):
            order = [calls.index(c) for c in (("forbid", x, y), ("forbid", y, x), ("link", x, y), ("shut", y, x), ("allow", y, x), ("opens", x, y))]
            self.assertEqual(order, sorted(order))

    def test_the_pool_comes_back_after_a_save_that_should_be_refused(self):
        lab, pools = real(mock.MagicMock()), ["198.51.100.0/24"]
        lab.pool.side_effect = lambda site: pools[-1]
        lab.service.return_value = {"config": {"network": {"cidrPool": pools[0], "zone": "z"}}}
        lab.call.side_effect = lambda method, path, body: pools.append(body["config"]["network"]["cidrPool"]) or Answer(200, {}, "")
        with self.assertRaises(Failed), drill.other_pool(lab, {"service": "S"}) as halve:
            drill.need(halve().status == 409, "refused")
        self.assertEqual(pools, ["198.51.100.0/24", "198.51.100.0/25", "198.51.100.0/24"])

    def test_the_overlap_goes_also_when_the_tunnel_stays(self):
        sites = [{"service": f"S{i}"} for i in range(3)]
        lab, stored = real(mock.MagicMock()), []
        lab.sites, lab.gateways_made = sites, [sites[2]]
        lab.pool.side_effect = lambda site: stored[-1] if stored and site is sites[2] else f"198.51.{sites.index(site)}.0/24"
        lab.hook.side_effect = lambda name, stdin: stored.append(re.search(r'"([\d./]+)"', stdin)[1])
        lab.set_gateway.return_value = Answer(200, {}, "")
        lab.remove_tunnel.side_effect = Unrun("no ssh")
        with self.assertRaises(Unrun):
            drill.third_overlap(lab)
        self.assertEqual(stored, ["198.51.1.0/24", "198.51.2.0/24"])

    def test_a_replica_that_had_finished_is_no_takeover(self):
        for status, tries, error in (("connected", 6, Unrun), ("connecting", 1, None)):
            lab = mock.MagicMock()
            lab.row.return_value = {"status": status}
            lab.call.side_effect = Unrun("it is down")
            with self.subTest(status), self.assertRaises(error) if error else contextlib.nullcontext():
                drill.takeover(lab)
            self.assertEqual(lab.hook.call_count, 2 * tries)

    def test_the_rule_of_a_node_is_found_by_its_comment(self):
        undo = drill.breaks(None, {"nodes": {"n1": "n1"}}, {"vmid": 101})[1][2][2]
        rules = json.dumps([{"pos": 0, "comment": "peerdrill"}, {"pos": 1}, {"pos": 2, "comment": "peerdrill"}])
        with tempfile.TemporaryDirectory() as d:
            pathlib.Path(d, "pvesh").write_text(f"#!/bin/sh\n[ $1 = get ] && echo '{rules}' || echo \"$*\" >> {d}/log\n")
            os.chmod(d + "/pvesh", 0o755)
            subprocess.run(["bash", "-c", undo], env={**os.environ, "PATH": d + ":" + os.environ["PATH"]}, check=True)
            self.assertEqual(pathlib.Path(d, "log").read_text().split("\n")[:-1], ["delete /nodes/n1/firewall/rules/2", "delete /nodes/n1/firewall/rules/0"])


class Probes(Case):
    def test_no_credentials_follow_a_redirect(self):
        seen = []

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                seen.append((self.path, self.headers["Authorization"]))
                self.send_response(302)
                self.send_header("Location", "/other")
                self.end_headers()

            def log_message(self, *args):
                pass
        with http.server.HTTPServer(("127.0.0.1", 0), Handler) as server:
            threading.Thread(target=server.serve_forever, daemon=True).start()
            self.lab.config["api"] = [f"http://127.0.0.1:{server.server_port}"]
            with self.assertRaises(Unrun):
                CALL(self.lab, "GET", "/x", who="token")
            server.shutdown()
        self.assertEqual(seen, [("/x", "Bearer token")])

    def test_a_probe_of_the_pod_that_did_not_run_is_not_a_closed_door(self):
        self.lab.kube = {"node": "198.51.100.9"}
        for code, text, want in ((0, "", True), (1, "TIMEOUT\ncommand terminated with exit code 1", False), (1, "REFUSED\n", False),
                                 (1, "Unable to connect to the server: TIMEOUT", None), (1, "OTHER: no such pod", None)):
            with mock.patch.object(Lab, "kubectl", side_effect=["", subprocess.CompletedProcess([], code, "", text)]):
                with self.subTest(text), self.assertRaises(Unrun) if want is None else contextlib.nullcontext():
                    self.assertEqual(self.lab.pod_reaches("198.51.100.20", 7000), want)

    def test_the_sync_has_to_be_held_all_the_time(self):
        for answers, error in ((["held=0.", "held=2.", "held=2."], None), (["held=2.", "held=1."], Unrun)):
            asked, left = [], list(answers)

            def sql(lab, name, stdin):
                asked.append(stdin.split()[0])
                return left.pop(0) if asked[-1] == "SELECT" else ""
            with mock.patch.object(Lab, "hook", sql), self.assertRaises(error) if error else contextlib.nullcontext():
                with self.lab.sync_held():
                    asked.append("the point")
            self.assertEqual((asked[-1], left, self.lab.owed), ("UPDATE", [], {}))
            self.assertEqual(asked.count("INSERT"), len(answers) - 1)

    def test_a_capture_touches_only_its_own_folder_and_process(self):
        with tempfile.TemporaryDirectory() as d:
            for name, text in (("tcpdump", "case \"$*\" in *-w*) for a; do case $a in */pcap) : > $a;; esac; done; exec sleep 60;; *) echo line;; esac"),
                               ("setsid", 'exec "$@"'), ("sleep", "[ $1 = 60 ] && exec /bin/sleep 60; exec /bin/sleep 0.3")):
                pathlib.Path(d, name).write_text("#!/bin/bash\n" + text + "\n")
                os.chmod(f"{d}/{name}", 0o755)
            commands = []

            def ssh(lab, site, node, command, check=True, **_):
                commands.append(command)
                done = subprocess.run(["bash", "-c", command], env={**os.environ, "PATH": d + ":" + os.environ["PATH"]}, capture_output=True, text=True)
                if check:
                    self.assertEqual(done.returncode, 0, command + done.stderr)
                return done.stdout
            with mock.patch.object(Lab, "ssh", ssh), self.lab.capture(None, "n1", "net 198.51.100.0/24") as got:
                folder = re.search(r"/var/tmp/peerdrill\.\w+", commands[1])[0]
                self.assertTrue(os.path.exists(folder + "/pcap"))
            self.assertEqual(got["lines"], ["line"])
            self.assertFalse(os.path.exists(folder))
            self.assertNotIn("pkill", " ".join(commands))

    def test_until_tells_a_probe_that_could_not_run_from_one_that_said_no(self):
        with self.assertRaises(Failed):
            until(lambda: False, 0, "x")
        with self.assertRaises(Unrun):
            until(mock.Mock(side_effect=Unrun("no ssh")), 0, "x")

    def test_a_probe_without_an_answer_is_not_a_closed_door(self):
        vm = {"net": {"site": self.lab.sites[0]}, "vmid": 1, "node": "n1", "addr": "198.51.100.9"}
        self.lab.servers = {"a1": vm, "b1": vm}
        for answer in ('{"exitcode": 1, "err-data": "boom"}', '{"exitcode": 0}', "", '{"exitcode": 0, "out-data": "no json"}'):
            with mock.patch.object(Lab, "ssh", return_value=answer), self.assertRaises(Unrun):
                self.lab.shut("a1", "b1")
        with mock.patch.object(Lab, "ssh", return_value=json.dumps({"exitcode": 0, "out-data": '{"ok": true}'})), self.assertRaises(Failed):
            self.lab.shut("a1", "b1")

    def test_rules_that_join(self):
        def rule(source, dest, **more):
            return {"type": "forward", "action": "ACCEPT", "enable": 1, "source": source, "dest": dest, **more}
        a, b = "198.51.100.0/28", "198.51.100.16/28"
        sets = {"/cluster/firewall/ipset/p": [{"cidr": a}, {"cidr": b}]}
        for rules, count in (([rule(a, b)], 1), ([rule(b, a)], 1), ([rule("+dc/p", "+p")], 1), ([rule(a, a), rule(b, b)], 0), ([rule(a, b, enable=0)], 0),
                             ([rule(a, b, action="DROP")], 0), ([rule(a, None)], 1), ([rule(a + "," + b, "198.51.100.20")], 1)):
            with mock.patch.object(Lab, "pve", lambda lab, site, path: rules if path.endswith("/rules") else sets[path]):
                self.assertEqual(len(self.lab.joins(None, [a], [b])), count, rules)

    def test_the_clean_up_script_finds_the_noting_conntrack(self):
        with tempfile.TemporaryDirectory() as d:
            pathlib.Path(d, "conntrack").write_text(f"#!/bin/sh\necho \"$*\" >> {d}/real\n")
            os.chmod(d + "/conntrack", 0o755)
            script = pathlib.Path(d, "cleanup.py")
            script.write_text("import subprocess, sys\nsubprocess.run(['conntrack', '-L'])\n"
                              "subprocess.run(['conntrack', '-D', '--orig-src', '198.51.100.0/28', '--src-nat'])\n"
                              "sys.exit(subprocess.run(['conntrack', '-D', '--orig-src', '198.51.100.1', '--orig-dst', '198.51.100.2']).returncode)\n")

            def ssh(lab, site, node, command, **_):
                done = subprocess.run(["bash", "-c", command], env={**os.environ, "PATH": d + ":" + os.environ["PATH"]}, capture_output=True, text=True)
                self.assertEqual(done.returncode, 0, done.stderr)
                return done.stdout
            ended = ["-D --orig-src 198.51.100.0/28 --src-nat", "-D --orig-src 198.51.100.1 --orig-dst 198.51.100.2"]
            with mock.patch.object(Lab, "ssh", ssh), mock.patch.object(Lab, "pool", return_value="198.51.100.0/24"), mock.patch.object(lab_module, "SCRIPT", str(script)):
                self.assertEqual(self.lab.cleanup_pass(None, "n1"), (0, ended))
                self.assertEqual(pathlib.Path(d, "real").read_text().splitlines(), ["-V", "-L", *ended])
                self.assertEqual(self.lab.cleanup_pass(None, "n1", fail=True), (1, ended))
                self.assertEqual(pathlib.Path(d, "real").read_text().splitlines()[4:], ["-V", "-L", ended[0]])

    def test_a_subnet_for_a_moment_leaves_the_clean_up_nothing_to_end(self):
        """The installer's own script, on a node where Proxmox left the SNAT rule of each removed subnet that had one."""
        own, extra, subnets, sent = "198.51.100.0/28", "198.51.100.16/28", ["198.51.100.0/28"], []
        with tempfile.TemporaryDirectory() as d:
            rules, script = pathlib.Path(d, "rules"), pathlib.Path(d, "cleanup.py")
            form = "POSTROUTING -s %s -o vmbr0 -j SNAT --to-source 192.0.2.11\n"
            rules.write_text("-A " + form % own)
            pathlib.Path(d, "sdn").write_text("#version:1\n\tpost-up iptables -t nat -A " + form % own)
            text = (HERE.parents[1] / "installer/playbooks/files/proxcloud-snat-cleanup.py").read_text()
            for path, name in (("/etc/network/interfaces.d/sdn", "sdn"), ("/etc/pve/firewall/cluster.fw", "cluster.fw"), ("/run/network/.lock", "lock")):
                self.assertIn(f'= "{path}"', text)
                text = text.replace(f'= "{path}"', f'= "{d}/{name}"')
            script.write_text(text)
            for name, body in (("iptables", f'case "$*" in *" -S "*) cat {rules};; esac'), ("conntrack", "")):
                pathlib.Path(d, name).write_text(f"#!/bin/sh\n{body}\n")
                os.chmod(f"{d}/{name}", 0o755)

            def resource(lab, project, row, method="GET", suffix="", body=None):
                if body and body["action"] == "ADD_SUBNET":
                    sent.append(body["data"])
                    subnets.append(extra)
                    if body["data"].get("snat", True):  # the portal's default
                        rules.write_text(rules.read_text() + "-A " + form % extra)
                elif body:
                    subnets.remove(body["data"]["cidr"])
                return Answer(200, {"data": {"network": {"subnets": [*subnets]}}}, "")

            def ssh(lab, site, node, command, **_):
                done = subprocess.run(["bash", "-c", command], env={**os.environ, "PATH": d + ":" + os.environ["PATH"]}, capture_output=True, text=True)
                self.assertEqual(done.returncode, 0, done.stderr)
                return done.stdout
            with mock.patch.object(Lab, "ssh", ssh), mock.patch.object(Lab, "pool", return_value="198.51.100.0/24"), \
                    mock.patch.object(Lab, "resource", resource), mock.patch.object(lab_module, "SCRIPT", str(script)):
                self.lab.touch({"name": "a2", "id": "N", "project": {"id": "P"}})
                self.assertEqual((sent, subnets), ([{"snat": False}], [own]))
                self.assertEqual(self.lab.cleanup_pass(None, "n1"), (0, []))
                # The control: with the rule of such a subnet left behind, the script does end connections.
                rules.write_text(rules.read_text() + "-A " + form % extra)
                self.assertEqual(self.lab.cleanup_pass(None, "n1"), (0, [f"-D --orig-src {extra} --reply-dst 192.0.2.11"]))

    def test_what_a_node_has_of_a_tunnel(self):
        pools = {"SERVICE-1": "198.51.100.0/24", "SERVICE-2": "203.0.113.0/24", "SERVICE-3": "192.0.2.0/24"}
        with tempfile.TemporaryDirectory() as d:
            def node(**texts):
                for name in ("find", "systemctl", "nft", "ip", "wg"):
                    pathlib.Path(d, name).write_text("#!/bin/bash\n" + texts.get(name, "exit 3" if name == "systemctl" else "") + "\n")
                    os.chmod(f"{d}/{name}", 0o755)

            def ssh(lab, site, node, command, **_):
                done = subprocess.run(["bash", "-c", command], env={**os.environ, "PATH": d + ":" + os.environ["PATH"]}, capture_output=True, text=True)
                if done.returncode:
                    raise Unrun(done.stderr)
                return done.stdout
            site, other = self.lab.sites[:2]
            route = 'case "$*" in *"exact 203.0.113.0/24"*) echo "203.0.113.0/24 dev pcwan proto static";; esac'
            with mock.patch.object(Lab, "ssh", ssh), mock.patch.object(Lab, "pve", return_value=[]), mock.patch.object(Lab, "pool", lambda lab, site: pools[site["service"]]):
                node(nft="echo table inet filter", ip='[ "$1" = -o ] && echo "2: eth0: <UP>"; exit 0')
                self.assertEqual(self.lab.remains(site), "")
                self.assertFalse(self.lab.carries(site, other))
                for texts, want in (({"find": "echo /etc/proxcloud/peering.nft"}, "peering.nft"), ({"systemctl": "exit 0"}, "unit"), ({"nft": "echo table inet proxcloud_peering"}, "table inet"),
                                    ({"ip": '[ "$1" = -o ] && echo "7: pcwan: <UP>"; exit 0'}, "7: pcwan"), ({"ip": route}, "203.0.113.0/24 dev pcwan")):
                    node(**texts)
                    self.assertIn(want, self.lab.remains(site))
                for broken in ("find", "nft", "ip"):  # no answer is not "nothing"
                    node(**{broken: "exit 1"})
                    with self.subTest(broken), self.assertRaises(Unrun):
                        self.lab.remains(site)
                for ranges, want in (("203.0.113.0/24", True), ("(none)", False)):  # a handshake alone carries nothing
                    node(ip=route, wg=f"echo 'key {ranges}'")
                    self.assertEqual(self.lab.carries(site, other), want)


class Guest(unittest.TestCase):
    def test_listener_and_probes(self):
        with socket.create_server(("127.0.0.1", 0)) as s:
            free = s.getsockname()[1]
        with mock.patch.object(guest, "PORT", free):
            self.assertFalse(guest.tcp("127.0.0.1", free)["ok"])
            threading.Thread(target=guest.serve, daemon=True).start()
            guest.knock("127.0.0.1").close()
            self.assertEqual(guest.tcp("127.0.0.1", free), {"ok": True, "seen": "127.0.0.1"})
            self.assertTrue(guest.bulk("127.0.0.1", 3 << 20)["ok"])

    def test_a_probe_that_did_not_run_is_not_a_closed_door(self):
        def fails(error):
            return mock.patch.object(guest.socket, "create_connection", side_effect=error)
        for error in (OSError(errno.EMFILE, "x"), OSError(errno.EADDRNOTAVAIL, "x"), PermissionError(errno.EPERM, "x")):
            with self.subTest(error), fails(error), self.assertRaises(OSError):
                guest.tcp("127.0.0.1", 9)
        for error in (ConnectionRefusedError(errno.ECONNREFUSED, "x"), TimeoutError("timed out"), OSError(errno.EHOSTUNREACH, "x"), OSError(errno.ENETUNREACH, "x")):
            with self.subTest(error), fails(error):
                self.assertFalse(guest.tcp("127.0.0.1", 9)["ok"])
        with mock.patch.object(guest.socket, "socket") as s, fails(OSError(errno.ENETUNREACH, "x")), self.assertRaises(OSError):
            s.return_value.__enter__.return_value.connect.side_effect = OSError(errno.ENETUNREACH, "this server has no route")
            guest.tcp("198.51.100.9", 9)
        with fails(None) as opened, self.assertRaises(OSError):  # the port was open, so this is no closed door either
            opened.return_value = mock.MagicMock()
            opened.return_value.recv.side_effect = TimeoutError("timed out")
            guest.tcp("127.0.0.1", guest.PORT)
        for code, want in ((0, True), (1, False), (2, None), (-9, None)):
            with self.subTest(ping=code), mock.patch.object(guest.subprocess, "run", return_value=subprocess.CompletedProcess([], code)), \
                    self.assertRaises(SystemExit) if want is None else contextlib.nullcontext():
                self.assertEqual(guest.ping("127.0.0.1"), {"ok": want})


if __name__ == "__main__":
    unittest.main()
