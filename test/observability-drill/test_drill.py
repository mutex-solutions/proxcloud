#!/usr/bin/env python3
"""The self-test of the monitoring drill, without a lab: every point passes on the fake lab and notices its own fault."""
import contextlib
import io
import json
from pathlib import Path
import re
import signal
import subprocess
import sys
import tempfile
import unittest

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import drill  # noqa: E402
import fake_lab  # noqa: E402

# What is broken in the product: the point that has to fail, and a word of its reason.
FAULTS = {
    "no bearer needed": ("private-listener", "bearer"),
    "clock stands": ("facts", "clocks move"),
    "replica 2 keeps a token": ("revocation", "revoked token"),
    "path in a span": ("traces", "span of a request"),
    "takes the trace id": ("traces", "trace id of a caller"),
    "project open to others": ("customer-scrape", "customer B reads project A"),
    "token reads other projects": ("customer-scrape", "token of project B reads project A"),
    "token reads more": ("customer-scrape", "resource counts"),
    "state stands": ("customer-scrape", "stopped server"),
    "no memory figures": ("customer-scrape", "CPU and memory figures"),
    "CPU stuck high": ("customer-scrape", "CPU figure rises"),
    "tokens stay": ("suspension", "deleted project"),
    "figures stay": ("suspension", "deleted project"),
    "lock drops a charge": ("billing", "not the same ones"),
    "lock slows the clock": ("billing", "missed a minute"),
    "last beat is missed": ("billing", "last sample of the hour"),
    "lock slows the charge": ("billing", "differ"),
    "false alarm": ("alerts", "ProxCloudJobsWaiting"),
    "no alert": ("alerts", "fires"),
    "port stays open": ("default-off", "closed"),
    "level stays open": ("default-off", "answered 200, not 403"),
    "old build takes the token": ("back-and-forth", "earlier build"),
}


class DrillTests(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.folder = Path(folder.name)
        self.addCleanup(setattr, drill, "time", drill.time)
        self.addCleanup(signal.signal, signal.SIGTERM, signal.getsignal(signal.SIGTERM))

    def environment(self, lab):
        (self.folder / "work").mkdir()
        env = {"DRILL_WORK": str(self.folder / "work"), "DRILL_NAME": "drill", "DRILL_PROJECT_A": fake_lab.A, "DRILL_PROJECT_B": fake_lab.B,
               "DRILL_ORGANIZATION": fake_lab.ORGANIZATION, "DRILL_SQL": "false", "DRILL_PROMETHEUS_PORT": lab.urls[4].rpartition(":")[2],
               "DRILL_API_1": lab.urls[0], "DRILL_API_2": lab.urls[1] + "/", "DRILL_METRICS_1": lab.urls[2], "DRILL_METRICS_2": lab.urls[3]}
        for who in ("METRICS", "OPERATOR", "CUSTOMER_A", "CUSTOMER_B"):
            (self.folder / who).write_text(getattr(fake_lab, who) + "\n")
            env[f"DRILL_{who}_TOKEN_FILE"] = str(self.folder / who)
        (self.folder / "server.json").write_text('{"data": {"flavorId": "small", "networkIds": ["of-project-a"]}}')
        env["DRILL_SERVER_FILE"] = str(self.folder / "server.json")
        touch, remove = f"echo {fake_lab.OPERATOR}; touch '{self.folder}/%s'", f"rm '{self.folder}/%s'"
        env |= {"DRILL_SWITCH_OFF": touch % "off", "DRILL_SWITCH_ON": remove % "off", "DRILL_BLOCK_PROVIDER": touch % "blocked",
                "DRILL_UNBLOCK_PROVIDER": remove % "blocked", "DRILL_OLD_VERSION": touch % "old", "DRILL_NEW_VERSION": remove % "old",
                "DRILL_LOAD": 'test -n "$1" && ' + touch % "load", "DRILL_LOCK_SAMPLES": f"echo \"$1\" > '{self.folder}/locked'; exec sleep 300"}
        return env

    def play(self, fault="", only="", change=None):
        """(exit code, output, lab) of one run."""
        lab = fake_lab.Lab(self.folder, fault)
        self.addCleanup(lab.close)
        env = self.environment(lab)
        env |= change or {}
        drill.time = lab
        real = drill.Drill
        out = io.StringIO()

        def started(*args):
            lab.docker(*args)
            if args[0] == "run":
                Path(args[args.index("--cidfile") + 1]).write_text("id-of-" + args[args.index("--name") + 1])

        class WithLab(real):
            sql, docker = staticmethod(lab.sql), staticmethod(started)
        with contextlib.redirect_stdout(out):
            drill.Drill = WithLab
            try:
                code = drill.main(["--only", only] if only else [], env)
            finally:
                drill.Drill = real
        return code, out.getvalue(), lab

    def clean(self, lab, text):
        """Nothing of the drill is left in the lab, and no token in the output."""
        self.assertEqual((lab.tokens, lab.servers, lab.networks, set(lab.projects)), ({}, {}, {}, {fake_lab.A, fake_lab.B}))
        self.assertEqual([n for n in ("off", "blocked", "old", "locked") if lab.has(n)], [])
        for secret in ("token-of-", "pct_"):
            self.assertNotIn(secret, text)

    def test_a_good_lab_passes_every_point(self):
        code, text, lab = self.play()
        self.assertEqual((code, [line.split(" ")[0] for line in text.splitlines()]), (0, ["PASS"] * len(drill.POINTS)), text)
        self.assertEqual([line.split("  ")[1].split(":")[0] for line in text.splitlines()], list(drill.POINTS))
        self.clean(lab, text)
        started = [args[args.index("--name") + 1] for args in lab.calls if args[0] == "run"]
        self.assertEqual(started, ["drill-prometheus", "drill-collector"])
        self.assertEqual(lab.calls[2:], [("stop", "id-of-drill-collector"), ("start", "id-of-drill-collector")])

    def test_every_fault_is_noticed_and_everything_is_taken_back(self):
        self.assertEqual({point for point, _ in FAULTS.values()}, set(drill.POINTS))
        for fault, (point, word) in FAULTS.items():
            with self.subTest(fault=fault):
                self.setUp()
                code, text, lab = self.play(fault, point)
                self.assertEqual(code, 1, text)
                self.assertRegex(text, rf"^FAIL  {point}: .*{word}")
                if fault == "tokens stay":
                    lab.tokens.clear()  # the fault itself
                self.clean(lab, text)

    def test_a_point_without_its_settings_is_skipped_with_the_reason(self):
        missing = ("DRILL_SQL", "DRILL_SERVER_FILE", "DRILL_BLOCK_PROVIDER", "DRILL_OLD_VERSION", "DRILL_LOAD")
        code, text, lab = self.play(change=dict.fromkeys(missing, ""))
        self.assertEqual(code, 0, text)
        self.assertRegex(text, r"(?m)^SKIP  customer-scrape: set DRILL_SERVER_FILE")
        self.assertRegex(text, r"(?m)^SKIP  facts: set DRILL_SQL$")
        self.assertRegex(text, r"(?m)^SKIP  alerts: set DRILL_BLOCK_PROVIDER$")
        self.assertRegex(text, r"(?m)^PASS  revocation")
        self.clean(lab, text)

    def test_a_server_alone_does_not_prove_customer_scrapes(self):
        code, text, lab = self.play("only servers", "customer-scrape")
        self.assertEqual(code, 0, text)
        self.assertRegex(text, r"^SKIP  customer-scrape: project A has no DATABASE_CLUSTER resource")
        self.clean(lab, text)

    def test_a_create_without_an_answer_is_found_and_taken_back(self):
        for what, point in (("token", "revocation"), ("server", "traces"), ("project", "suspension")):
            with self.subTest(what=what):
                self.setUp()
                code, text, lab = self.play("lost " + what, point)
                self.assertEqual(code, 1, text)
                self.assertRegex(text, rf"^FAIL  {point}: POST .* answered 0\n$")
                self.assertGreater(lab.count, 0)
                self.clean(lab, text)

    def test_a_create_that_nobody_can_settle_is_named(self):
        code, text, lab = self.play("unheard token", "revocation")
        self.assertEqual(code, 1, text)
        self.assertRegex(text, r"(?m)^LEFT  do it by hand: revoke the token drill-\w+: no clear answer")
        self.clean(lab, text)

    def test_a_deletion_that_is_accepted_and_never_done_is_named(self):
        for fault, result in (("no room", "SKIP"), ("", "FAIL")):
            with self.subTest(result=result):
                self.setUp()
                (self.folder / "stalled").touch()
                code, text, lab = self.play(fault, "suspension")
                self.assertEqual(code, 1, text)
                self.assertRegex(text, rf"^{result}  suspension: ")
                name, = lab.names.values()
                self.assertRegex(text, rf"(?m)^LEFT  do it by hand: delete the project {name}: nothing is left of the deleted project.*: not within")
                self.assertEqual(list(lab.projects.values()), ["ENABLED", "ENABLED", "DELETE_IN_PROGRESS"])

    def test_a_server_that_cannot_be_built_leaves_no_project(self):
        code, text, lab = self.play("no room", "suspension")
        self.assertEqual(code, 0, text)
        self.assertRegex(text, r"^SKIP  suspension: the server")
        self.clean(lab, text)

    def test_the_whole_hour_with_the_lock_is_watched(self):
        for fault in ("", "late lock"):  # found at the first question, and at the second
            with self.subTest(fault=fault):
                self.setUp()
                code, text, lab = self.play(fault, "billing")
                self.assertEqual(code, 0, text)
                self.assertRegex(text, "^PASS  billing: 2 charges compared")
                self.assertGreaterEqual(lab.beats, 60 * 4)
                self.clean(lab, text)

    def test_the_lock_of_somebody_else_is_left_alone(self):
        code, text, lab = self.play(only="billing", change={"DRILL_LOCK_SAMPLES": f"echo somebody > '{self.folder}/locked'; exit 1"})
        self.assertEqual(code, 1, text)
        self.assertRegex(text, r"^FAIL  billing: the command in DRILL_LOCK_SAMPLES holds the lock")
        self.assertRegex(text, r"(?m)^LEFT  do it by hand: release the lock on server_use")
        self.assertTrue(lab.has("locked"))

    def test_a_lab_without_room_for_a_server_skips(self):
        code, text, lab = self.play("no room", "traces")
        self.assertEqual(code, 0, text)
        self.assertRegex(text, r"^SKIP  traces: the server")
        self.clean(lab, text)

    def test_what_cannot_be_taken_back_is_named(self):
        code, text, _ = self.play(only="alerts", change={"DRILL_UNBLOCK_PROVIDER": "false"})
        self.assertEqual(code, 1)
        self.assertRegex(text, r"(?m)^LEFT  do it by hand: free the way to Proxmox")

    def test_a_signal_takes_everything_back(self):
        code, text, lab = self.play(only="alerts", change={"DRILL_BLOCK_PROVIDER": f"touch '{self.folder}/blocked'; kill -TERM $PPID; sleep 1"})
        self.assertEqual(code, 130, text)
        self.clean(lab, text)

    def test_a_signal_while_a_change_is_taken_back_does_not_lose_it(self):
        once = f"test -e '{self.folder}/asked' || {{ touch '{self.folder}/asked'; kill -TERM $PPID; sleep 1; }}; rm '{self.folder}/blocked'"
        code, text, lab = self.play("no alert", "alerts", {"DRILL_UNBLOCK_PROVIDER": once})
        self.assertEqual(code, 130, text)
        self.clean(lab, text)

    def test_the_shipped_files_are_what_prometheus_gets(self):
        for scheme, change in (("http", {}), ("https", {}), ("https", {"DRILL_CA_FILE": "ca"}), ("https", {"DRILL_CA_FILE": "ca", "DRILL_METRICS_SERVER_NAME": "one.example.org"})):
            with self.subTest(scheme=scheme, change=change):
                self.setUp()
                lab = fake_lab.Lab(self.folder)
                self.addCleanup(lab.close)
                env = self.environment(lab) | {"DRILL_METRICS_1": scheme + "://a.example.org:9464", "DRILL_METRICS_2": scheme + "://b.example.org:9464"}
                made = drill.Drill(env)
                if "DRILL_CA_FILE" in change:
                    (self.folder / "ca").write_text("certificate")
                    made.env |= change | {"DRILL_CA_FILE": str(self.folder / "ca")}
                made.files()
                text = (self.folder / "work/prometheus/scrape.yaml").read_text()
                self.assertIn('targets: ["a.example.org:9464", "b.example.org:9464"]', text)
                self.assertIn(f"scheme: {scheme}\n", text)
                tls = json.loads(re.search(r"(?m)^    tls_config: (.*)$", text)[1])
                self.assertEqual(tls, {k: v for k, v in (("ca_file", "/etc/prometheus/proxcloud/ca.pem" if "DRILL_CA_FILE" in change else ""),
                                                         ("server_name", change.get("DRILL_METRICS_SERVER_NAME"))) if v})
                self.assertEqual((self.folder / "work/prometheus/proxcloud/ca.pem").exists(), "ca_file" in tls)
                self.assertIn("ProxCloudMeteringStale", (self.folder / "work/prometheus/alerts.yaml").read_text())
                json.loads((self.folder / "work/collector.yaml").read_text())

    def test_sql_goes_to_the_owners_command(self):
        lab = fake_lab.Lab(self.folder)
        self.addCleanup(lab.close)
        made = drill.Drill(self.environment(lab) | {"DRILL_SQL": "tr ' ' '\\t'"})
        self.assertEqual(made.sql("SELECT 1"), [["SELECT", "1"]])
        made.env["DRILL_SQL"] = "echo secret >&2; exit 3"
        with self.assertRaisesRegex(drill.Fail, "^the command in DRILL_SQL failed with 3"):
            made.sql("SELECT 1")

    def run_sh(self, *args, **env):
        """(result of run.sh, what it asked of Docker) with a Docker that cannot start the collector."""
        (self.folder / "bin").mkdir()
        (self.folder / "tmp").mkdir()
        docker = self.folder / "bin/docker"
        docker.write_text(f"""#!/bin/sh
echo "$@" >> '{self.folder}/calls'
case "$*" in *-collector*) exit 125 ;; run*) echo id-1 > "$4" ;; esac
""")
        docker.chmod(0o755)
        done = subprocess.run(["bash", str(HERE / "run.sh"), *args], capture_output=True, text=True, timeout=60,
                              env={**env, "PATH": f"{self.folder}/bin:/usr/bin:/bin:/usr/local/bin", "TMPDIR": str(self.folder / "tmp")})
        self.assertEqual(list((self.folder / "tmp").iterdir()), [])
        calls = self.folder / "calls"
        return done, calls.read_text().splitlines() if calls.exists() else []

    def test_list_needs_no_lab_and_no_docker(self):
        done, calls = self.run_sh("--list")
        self.assertEqual((done.returncode, calls), (0, []), done.stderr)
        self.assertEqual([line.split(" ")[0] for line in done.stdout.splitlines()], list(drill.POINTS))

    def test_only_containers_of_this_run_are_removed(self):
        lab = fake_lab.Lab(self.folder)
        self.addCleanup(lab.close)
        env = {k: v for k, v in self.environment(lab).items() if k not in ("DRILL_WORK", "DRILL_NAME")}
        done, calls = self.run_sh("--only", "facts", **env)
        self.assertEqual(done.returncode, 1, done.stderr)
        self.assertRegex(done.stdout, "^FAIL  start: docker run failed")
        self.assertEqual([c.split(" ")[0] for c in calls], ["run", "run", "rm"])
        self.assertEqual(calls[-1], "rm -f id-1")


if __name__ == "__main__":
    unittest.main()
