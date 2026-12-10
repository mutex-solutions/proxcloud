"""Self-test of compat.py's outbound allow-list checks, without a network: each one fails when its rule is taken out.

    python3 -m unittest discover -s test/e2b-compat -p 'test_*.py'    # the installer job of test.yml runs it

The fake sandbox below is a small model of the egress policy, written here. `bug` takes one rule out of it. This
shows that each check line notices its rule missing. It reads no product code, so no change to the product can fail
it: the policy the product renders is held by the Go tests (TestEgressPolicy, TestEgressPolicyGolden,
TestNativeNetworkOnCreateAndReplace, TestNativeAndSDKCreateRenderTheSamePolicy), and what a cluster enforces by a
run of compat.py against a location.
"""
import contextlib
import importlib.util
import io
import ipaddress
from pathlib import Path
import sys
import types
import unittest
from unittest import mock

sys.modules.setdefault("e2b", types.SimpleNamespace(Sandbox=object, SandboxQuery=object))
spec = importlib.util.spec_from_file_location("compat", Path(__file__).with_name("compat.py"))
compat = importlib.util.module_from_spec(spec)
spec.loader.exec_module(compat)

NAMES = {
    compat.NAME: "93.184.215.14",
    compat.OTHER_NAME: compat.LISTED,
    compat.ZONE: "78.46.204.247",
    compat.PRIVATE_NAME: "10.96.0.1",
    "1-1-1-1." + compat.ZONE: "1.1.1.1",
    "a.1-0-0-1." + compat.ZONE: "1.0.0.1",
}


class FakeSandbox:
    def __init__(self, allow_out=None, bug="", dead=()):
        self.allow, self.bug, self.dead, self.learned = allow_out, bug, dead, set()
        self.files = types.SimpleNamespace(write=lambda path, data: None)
        self.commands = types.SimpleNamespace(run=self.run)

    def kill(self):
        pass

    def listed(self, host):
        for rule in self.allow:
            if self.bug == "every lookup opens" or (rule == host and self.bug != "a listed name opens nothing"):
                return True
            if rule.startswith("*.") and self.bug != "wildcard matches nothing":
                zone = rule[1:]
                if host == zone[1:] and self.bug == "wildcard matches the apex":
                    return True
                if host.endswith(zone) and ("." not in host[: -len(zone)] or self.bug == "wildcard matches any depth"):
                    return True
        return False

    def reaches(self, addr, port):
        if addr in self.dead:
            return False
        if ipaddress.ip_address(addr).is_private and self.bug != "no guardrail":
            return False
        if self.allow is None or self.bug == "policy missing":
            return True
        if (addr in self.allow and self.bug != "a listed address opens nothing") or addr in self.learned:
            return True
        domains = any(not rule[0].isdigit() for rule in self.allow)
        if domains and self.bug == "a domain rule opens every address":
            return True
        if addr != compat.RESOLVER or not domains or self.bug == "resolver closed":
            return False
        return port == 53 or self.bug == "resolver on every port"

    def run(self, cmd):
        host, port = cmd.split()[2], int(cmd.split()[3])
        addr = host if host[0].isdigit() and host[-1].isdigit() else NAMES.get(host)
        unlisted = self.allow is not None and addr != host and not self.listed(host)
        if addr is None or (unlisted and self.bug == "DNS answers listed names only"):
            return types.SimpleNamespace(stdout="noname\n")
        if self.allow is not None and addr != host and self.listed(host):
            self.learned.add(addr)
        return types.SimpleNamespace(stdout=("open " if self.reaches(addr, port) else "blocked ") + addr + "\n")


def run(bug="", dead=()):
    out = io.StringIO()
    with contextlib.redirect_stdout(out):
        try:
            compat.egress_allow_lists(lambda allow_out: FakeSandbox(allow_out, bug, dead), FakeSandbox(dead=dead))
        except SystemExit:
            pass
    return [line for line in out.getvalue().splitlines() if line.startswith("FAIL")]


class EgressChecks(unittest.TestCase):
    def test_passes_with_every_rule_in_place(self):
        self.assertEqual(run(), [])

    def test_each_rule_taken_out_fails_its_check(self):
        for bug, failed in {
            "policy missing": "allow list by address blocks an unlisted address",
            # A sandbox that reaches nothing passes every "blocked" line: the "opens" lines are what catches it.
            "a listed address opens nothing": "allow list by address opens the listed address",
            "a listed name opens nothing": "allow list by domain opens the listed name",
            "wildcard matches nothing": "wildcard opens a name one label deep",
            "a domain rule opens every address": "allow list by domain blocks an address nobody looked up",
            "every lookup opens": "allow list by domain blocks a name that is not listed",
            # The guide: DNS answers for every name. A name that does not resolve is not a blocked connection.
            "DNS answers listed names only": "allow list by domain blocks a name that is not listed",
            # Without it a policy that never opens the resolver passes "on port 53 only".
            "resolver closed": "a domain rule reaches its resolver on port 53",
            "resolver on every port": "a domain rule opens its resolver on port 53 only",
            "no guardrail": "a listed name that resolves to a private address stays blocked",
            "wildcard matches the apex": "wildcard does not open the apex",
            "wildcard matches any depth": "wildcard does not open a name two labels deep",
        }.items():
            with self.subTest(bug):
                fails = run(bug)
                self.assertEqual(len(fails), 1, fails)
                self.assertIn(failed, fails[0])

    def test_a_dead_target_fails_the_control_instead_of_passing(self):
        fails = run(dead=(compat.UNLISTED,))
        self.assertEqual(len(fails), 1, fails)
        self.assertIn("control: the open sandbox reaches " + compat.UNLISTED, fails[0])

    def test_a_blocked_name_counts_only_when_its_address_is_private(self):
        # A listed name on a public address where nothing listens is blocked too, and proves nothing.
        NAMES[compat.PRIVATE_NAME] = "93.184.215.99"
        self.addCleanup(NAMES.__setitem__, compat.PRIVATE_NAME, "10.96.0.1")
        fails = run(dead=("93.184.215.99",))
        self.assertEqual(len(fails), 1, fails)
        self.assertIn(compat.PRIVATE_NAME + " resolves to a private address", fails[0])

    def test_the_live_run_starts_its_sandboxes_in_allow_list_mode(self):
        # Without deny_out the sandbox has the default policy; main() is covered by a live run only.
        self.addCleanup(compat.started.clear)
        with mock.patch.object(compat, "Sandbox") as sandbox:
            compat.restricted([compat.LISTED])
        self.assertEqual(sandbox.create.call_args.kwargs["network"], {"allow_out": [compat.LISTED], "deny_out": ["0.0.0.0/0"]})
        self.assertLessEqual({"egress_allow_lists", "restricted"}, set(compat.main.__code__.co_names))


if __name__ == "__main__":
    unittest.main()
