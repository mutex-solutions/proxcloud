#!/usr/bin/env python3
"""The Go jobs of test.yml: the shards of go-guest cover every real-guest test once and the parts of go-platform every
integration test of the other packages once. The go-integration parts cover test/integration and cmd/api once.
A database test that skips fails its job, and go_test_report.py fails where a shard would otherwise turn green with
nothing tested. What the workflows download with a tool that tries once goes through retry.sh.

Uses the installer lane's Python/PyYAML; no network, no Go, no Docker.
"""
import importlib.util
import io
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import unittest

import yaml

ROOT = Path(__file__).resolve().parents[3]
spec = importlib.util.spec_from_file_location("go_test_report", ROOT / ".github/scripts/go_test_report.py")
report = importlib.util.module_from_spec(spec)
spec.loader.exec_module(report)

WORKFLOW = yaml.safe_load((ROOT / ".github/workflows/test.yml").read_text(encoding="utf-8"))
SHARDS = WORKFLOW["jobs"]["go-guest"]["strategy"]["matrix"]["include"]


def guest_files():
    """Guest tests for go-guest. mail-guest runs the tests with the extra mail tag."""
    found = []
    for path in sorted(ROOT.glob("**/*.go")):
        if "node_modules" in path.relative_to(ROOT).parts:
            continue
        build = re.search(r"(?m)^//go:build (.+)$", path.read_text(encoding="utf-8", errors="replace"))
        if (build and build.group(1) == "integration && guest && mail"
                and path.relative_to(ROOT).match("test/integration/mail_*_test.go")
                and all(name.startswith("TestMail") for name in tests_in(path))):
            continue
        if build and re.search(r"\bguest\b", build.group(1)):
            found.append(path)
    return found


def tests_in(path):
    # Fuzz tests and examples too: go test runs them by the same -run pattern, so a name without a shard runs nowhere.
    return re.findall(r"(?m)^func ((?:Test|Fuzz|Example)\w*)\(", path.read_text(encoding="utf-8"))


def tests_in_pattern(pattern):
    """The names of the pattern ^(TestA|TestB)$ that tagged_tests.sh prints."""
    return re.fullmatch(r"\^\((.*)\)\$\n", pattern).group(1).split("|")


def shards_of(name):
    """The shards whose -run matches name and whose -skip does not (go test matches both unanchored)."""
    return [s["shard"] for s in SHARDS
            if re.search(s["run"], name) and not (s["skip"] and re.search(s["skip"], name))]


class GuestShardTests(unittest.TestCase):
    def test_guest_files_hold_only_TestLB_or_TestApp_tests_in_test_integration(self):
        # A guest test runs only in go-guest, whose patterns start with ^TestLB or ^TestApp: any other name would run nowhere.
        files = guest_files()
        self.assertGreaterEqual(len(files), 8, "no guest file found: this test reads nothing")
        for path in files:
            rel = path.relative_to(ROOT).as_posix()
            self.assertEqual(path.parent, ROOT / "test/integration", f"{rel}: go-guest runs ./test/integration only")
            self.assertRegex(path.read_text(encoding="utf-8"), r"(?m)^//go:build integration && guest$", rel)
            for name in tests_in(path):
                self.assertTrue(name.startswith(("TestLB", "TestApp")), f"{rel}: {name} has the guest tag and no shard runs it")

    def test_mail_guest_runs_every_mail_fixture_once(self):
        job = WORKFLOW["jobs"]["mail-guest"]
        names = [name for path in (ROOT / "test/integration").glob("mail_*_test.go")
                 if path.read_text().startswith("//go:build integration && guest && mail\n") for name in tests_in(path)]
        self.assertIn("TestMailTogether", names)
        self.assertCountEqual(names, [name for leg in job["strategy"]["matrix"]["include"] for name in leg["expect"].split()])
        step = job["steps"][-1]
        self.assertEqual(step["env"]["EXPECT"], "${{ matrix.expect }}")
        for part in ("-tags=integration,guest,mail", '-run "^(${EXPECT// /|})$"', '--expect "$EXPECT"'):
            self.assertIn(part, step["run"])

    def test_every_guest_test_is_in_exactly_one_shard_and_on_its_list(self):
        guests = {name for path in guest_files() for name in tests_in(path)}
        self.assertGreaterEqual(len(guests), 9)
        for name in sorted(guests):
            self.assertEqual(len(shards_of(name)), 1, f"{name} matches the shards {shards_of(name)}")
        for shard in SHARDS:
            runs = {name for name in guests if shards_of(name) == [shard["shard"]]}
            self.assertEqual(set(shard["expect"].split()), runs,
                             f"shard {shard['shard']}: its expect list must be the guest tests it runs")

    def test_the_patterns_partition_TestLB_by_construction(self):
        # Names that do not exist yet: whatever a new guest test is called, one shard and only one runs it.
        for name in ("TestLB", "TestLBNew", "TestLBNewUDP", "TestLBUDPStopStart", "TestLBUDPStopStartTwice",
                     "TestLBApplianceUDPStopStartUDP", "TestLBApplianceTLSUDPX", "TestLBApplianceUDPX",
                     "TestLBXApplianceUDP", "TestLBApplianceServesWhatIsRecordedTwice",
                     "TestLBApplianceServesWhatIsRecordedUDP", "TestLBXApplianceServesWhatIsRecorded"):
            self.assertEqual(len(shards_of(name)), 1, f"{name} matches the shards {shards_of(name)}")
        self.assertEqual(shards_of("TestPVEUDP"), [])
        self.assertEqual(shards_of("TestAppGuest"), ["apps"])
        self.assertEqual(shards_of("TestAppNewUDP"), ["apps"])
        # A shard of one test names it anchored at both ends, so that a longer name falls to the shard of the rest.
        self.assertEqual(shards_of("TestLBApplianceUDP"), ["udp-a"])
        self.assertEqual(shards_of("TestLBApplianceUDPX"), ["udp-b"])
        self.assertEqual(shards_of("TestLBApplianceServesWhatIsRecorded"), ["other-a"])
        self.assertEqual(shards_of("TestLBApplianceServesWhatIsRecordedTwice"), ["other-b"])
        for shard in SHARDS:
            # go test splits a pattern at every unbracketed slash into one pattern per subtest level: none here.
            self.assertNotIn("/", shard["run"] + shard["skip"], shard["shard"])
            self.assertTrue(shard["run"].startswith(("^TestLB", "^TestApp")), shard["shard"])
            if len(shard["expect"].split()) == 1 and shard["run"].endswith("$"):
                self.assertEqual(shard["run"], "^%s$" % shard["expect"], shard["shard"])

    def test_go_guest_requires_ipvs_and_counts_its_passes(self):
        job = WORKFLOW["jobs"]["go-guest"]
        self.assertEqual(job["env"]["LB_UDP_REQUIRE_IPVS"], "1")
        self.assertFalse(job["strategy"]["fail-fast"])
        steps = {step.get("name"): step for step in job["steps"]}
        self.assertEqual(steps["Kernel IPVS for the UDP load balancer tests"]["run"], "sudo modprobe ip_vs")
        run = steps["Real-guest tests (${{ matrix.shard }})"]["run"]
        for part in ('-count="$COUNT"', '-timeout "$GO_TIMEOUT"', "-tags=integration,guest", '-run "$RUN" -skip "$SKIP"',
                     '| python3 .github/scripts/go_test_report.py --expect "$EXPECT"'):
            self.assertIn(part, run)

    def test_the_nightly_loops_every_guest_test_20_times_inside_6_hours(self):
        # A pull request, the merge queue and main run each guest test once, from no test cache, on one replica; the
        # nightly run (schedule, or the same run started by hand: workflow_dispatch, no inputs) runs every shard on 4
        # replicas of -count=5: 20 runs of every guest test, each replica a job that test-gate needs green, with its
        # own limits under GitHub's 6 hours for a job.
        self.assertEqual(WORKFLOW[True]["schedule"], [{"cron": "41 19 * * *"}])
        self.assertIsNone(WORKFLOW[True]["workflow_dispatch"])
        nightly = "(github.event_name == 'schedule' || github.event_name == 'workflow_dispatch')"
        job = WORKFLOW["jobs"]["go-guest"]
        matrix = job["strategy"]["matrix"]
        self.assertEqual(matrix["rep"], "${{ fromJSON(%s && '[1, 2, 3, 4]' || '[1]') }}" % nightly)
        self.assertEqual(job["env"]["COUNT"], "${{ %s && 5 || 1 }}" % nightly)
        # Replicas x COUNT: the 20 runs of every guest test a tag's nightly evidence stands for.
        reps = json.loads(re.search(r"&& '(\[.*?\])'", matrix["rep"]).group(1))
        count = int(re.search(r"&& (\d+) \|\|", job["env"]["COUNT"]).group(1))
        self.assertEqual((len(reps), len(set(reps)), len(reps) * count), (4, 4, 20))
        self.assertEqual(job["env"]["GO_TIMEOUT"], "${{ %s && '90m' || '35m' }}" % nightly)
        self.assertEqual(job["timeout-minutes"], "${{ %s && 100 || 40 }}" % nightly)  # < 360
        self.assertEqual(job["strategy"]["max-parallel"], "${{ %s && 10 || 20 }}" % nightly)
        # A replica's name tells it apart from the others of its shard; by day the name is the shard's alone.
        self.assertEqual(job["name"], "go-guest (${{ matrix.shard }}${{ %s && format(' {0}/4', matrix.rep) || '' }})"
                         % nightly)
        # Every shard is a value of the matrix, so its include entry adds run/skip/expect to each of its replicas
        # and never makes a combination of its own.
        self.assertEqual(matrix["shard"], [s["shard"] for s in SHARDS])
        for shard in SHARDS:
            self.assertNotIn("rep", shard)
        # No other condition of the file names one of the two events without the other.
        text = (ROOT / ".github/workflows/test.yml").read_text(encoding="utf-8")
        self.assertEqual(text.count("github.event_name == 'schedule'"), text.count(nightly))
        self.assertEqual(text.count("github.event_name == 'workflow_dispatch'"), text.count(nightly))
        self.assertIn("needs.changes.outputs.go_guest == 'true'", job["if"])
        # test-gate judges go-guest as one result: every replica of every shard must be green.
        self.assertIn("go-guest", WORKFLOW["jobs"]["test-gate"]["needs"])

    def test_the_integration_tests_run_once_and_the_gate_waits_for_them(self):
        jobs = WORKFLOW["jobs"]
        runs = [(name, step) for name, job in jobs.items() for step in job.get("steps", [])
                if "-tags=integration " in step.get("run", "") and "./test/integration/..." in step["run"]]
        self.assertEqual([name for name, _ in runs], ["go-integration"])
        self.assertIn("go-integration", jobs["test-gate"]["needs"])
        step = runs[0][1]
        self.assertIn('./cmd/api/...', step["run"])
        self.assertIn('-run "$RUN" -skip "$SKIP"', step["run"])
        self.assertEqual(step["env"]["RUN"], "${{ matrix.run }}")
        self.assertEqual(step["env"]["SKIP"], "${{ matrix.skip }}")

        first, rest = jobs["go-integration"]["strategy"]["matrix"]["include"]
        live_ceph = "^TestCephE2E"
        self.assertEqual(first["skip"], live_ceph)
        # A prefix and its complement cover any new name without an allowlist. No slash can select subtests.
        self.assertRegex(first["run"], r"^\^Test\[[A-Z]-[A-Z]\]$")
        self.assertEqual(rest["run"], "")
        self.assertEqual(rest["skip"], f"{first['run']}|{live_ceph}")

        for package in ("test/integration", "cmd/api"):
            names = {name for path in (ROOT / package).rglob("*_test.go")
                     if not re.search(r"(?m)^//go:build .*\b(guest|cephlive)\b", path.read_text(encoding="utf-8"))
                     for name in tests_in(path) if name != "TestMain" and not re.search(live_ceph, name)}
            self.assertTrue(names, package)
            selected = [name for part in (first, rest) for name in names
                        if re.search(part["run"], name) and not re.search(part["skip"], name)]
            self.assertCountEqual(selected, names, package)

    def test_every_integration_test_outside_go_integration_is_in_one_part_of_go_platform(self):
        # The names come from the files as in the job itself: a package that is in no part, or a build constraint that
        # tagged_tests.sh does not read, would leave its tests unrun with every check green.
        want = {}
        for path in sorted(ROOT.glob("**/*_test.go")):
            rel = path.relative_to(ROOT)
            build = re.search(r"(?m)^//go:build (.+)$", path.read_text(encoding="utf-8", errors="replace"))
            if "node_modules" in rel.parts or not build or not re.search(r"\bintegration\b", build.group(1)) \
                    or rel.parts[:2] in (("test", "integration"), ("cmd", "api")):
                continue
            self.assertEqual(build.group(1), "integration", rel)
            want.setdefault(f"./{rel.parent.as_posix()}", set()).update(set(tests_in(path)) - {"TestMain"})
        self.assertGreaterEqual(sum(map(len, want.values())), 300, "no tagged test found: this test reads nothing")
        job = WORKFLOW["jobs"]["go-platform"]
        ran = {package: [] for package in want}
        for part in job["strategy"]["matrix"]["include"]:
            for package in part["packages"].split():
                result = subprocess.run(["bash", str(ROOT / ".github/scripts/tagged_tests.sh"), part["pick"], part["drop"], package],
                                        cwd=ROOT, capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stderr)
                ran[package] += tests_in_pattern(result.stdout)
        for package, names in want.items():
            self.assertEqual(sorted(ran[package]), sorted(names), f"{package}: each test runs in one part of go-platform")
        run = next(step for step in job["steps"] if step.get("name") == "Platform integration tests (${{ matrix.part }})")
        self.assertIn('tagged_tests.sh "$PICK" "$DROP" $PACKAGES', run["run"])
        self.assertRegex(run["run"], r"go_test_report\.py --no-skip$")
        self.assertIn("go-platform", WORKFLOW["jobs"]["test-gate"]["needs"])

    def test_a_database_test_that_skips_fails_its_job(self):
        # Every variable that names a test's PostgreSQL is set by a job that fails when a test that needs it skips.
        text = (ROOT / ".github/workflows/test.yml").read_text(encoding="utf-8")
        named = set()
        for path in ROOT.glob("**/*_test.go"):
            if "node_modules" not in path.relative_to(ROOT).parts:
                named |= set(re.findall(r'Getenv\("(\w*(?:TEST_PG|TEST_POSTGRES|PG_SOCKET|TEST_SOCKET))"\)', path.read_text(encoding="utf-8")))
        self.assertGreaterEqual(len(named), 8)
        for name in sorted(named - {"METAL_TEST_PG"}):  # its tests take TEMPLATEUPDATES_TEST_POSTGRES too
            self.assertRegex(text, rf"\b{name}[:=]", f"no job sets {name}")
        for job, flag in (("go-test", "--no-skip _TEST_POSTGRES"), ("go-integration", "go_test_report.py --no-skip"),
                          ("go-platform", "--no-skip KAMAJI_GPU_LEASE_TEST_SOCKET")):
            self.assertRegex("\n".join(step.get("run", "") for step in WORKFLOW["jobs"][job]["steps"]), rf"(?m){re.escape(flag)}$", job)

    def test_every_go_test_reports_and_every_job_has_a_budget(self):
        for name, job in WORKFLOW["jobs"].items():
            budget = job.get("timeout-minutes", 999)
            if name == "go-guest":  # 40 by day; the nightly limit is checked by the nightly test above
                budget = int(re.fullmatch(r"\$\{\{ \(github\.event_name == 'schedule' \|\| github\.event_name == "
                                          r"'workflow_dispatch'\) && 100 \|\| (\d+) \}\}", budget).group(1))
            self.assertLessEqual(budget, 40, f"job {name}: timeout-minutes")
            for step in job.get("steps", []):
                for line in step.get("run", "").splitlines():
                    if re.search(r"\bgo test\b", line):
                        self.assertIn("go test -json", line, f"job {name}: {line.strip()}")
                        self.assertRegex(line, r"2>&1 \| python3 (\.\./\.\./)?\.github/scripts/go_test_report\.py", name)
                        self.assertEqual(job.get("defaults", {}).get("run", {}).get("shell"), "bash",
                                         f"job {name}: a pipe needs pipefail (shell: bash)")
        for name in ("go-test", "go-integration"):
            self.assertNotIn("guest", "\n".join(step.get("run", "") for step in WORKFLOW["jobs"][name]["steps"]), name)

    def test_only_pull_requests_cancel_runs(self):
        for workflow in ("test.yml", "docker.yml"):
            text = (ROOT / ".github/workflows" / workflow).read_text(encoding="utf-8")
            concurrency = yaml.safe_load(text)["concurrency"]
            self.assertEqual(concurrency["cancel-in-progress"], "${{ github.event_name == 'pull_request' }}", workflow)
            # A run that is not a pull request is a group of its own: never cancelled, never queued behind another.
            self.assertTrue(concurrency["group"].endswith("${{ github.event.pull_request.number || github.run_id }}"),
                            workflow)


class DownloadTests(unittest.TestCase):
    def test_modules_and_images_are_there_before_the_tests(self):
        retry = "bash .github/scripts/retry.sh "
        jobs = 0
        for name, job in [job for path in ROOT.glob(".github/workflows/*.yml")
                          for job in yaml.safe_load(path.read_text(encoding="utf-8"))["jobs"].items()]:
            runs = [step.get("run", "") for step in job.get("steps", [])]
            first = next((i for i, run in enumerate(runs) if re.search(r"\bgo test\b|sso-drill/run\.sh|\bmake test\b", run)), None)
            if first is None:
                continue
            jobs += 1
            want = [] if name == "installer" else ["go mod download"]
            if name == "installer" or "cd test/policy" in "\n".join(runs):  # the installer's tests run test/policy
                want.append("go -C test/policy mod download")
            if re.search(r"tags=integration", "\n".join(runs)):
                want += ["docker pull -q postgres:17-alpine", "docker pull -q testcontainers/ryuk:"]
            for command in want:
                self.assertIn(retry + command, "\n".join(runs[:first]), f"job {name}")
        self.assertEqual(jobs, 8)

    def test_the_pulled_postgresql_is_the_one_the_tests_start(self):
        images = {image for path in ROOT.glob("**/*_test.go") if "node_modules" not in path.parts
                  for image in re.findall(r'tcpostgres\.Run\([^,]+, "([^"]+)"', path.read_text(encoding="utf-8"))}
        self.assertEqual(images, {"postgres:17-alpine"})

    def test_a_test_pulls_its_image_before_it_starts_a_container(self):
        pulled = 0
        for path in ROOT.glob("**/*_test.go"):
            if "node_modules" in path.parts:
                continue
            for func in re.split(r"(?m)^func ", path.read_text(encoding="utf-8"))[1:]:
                for start in re.finditer(r"testcontainers\.(GenericContainer|Run)\(", func):
                    image = re.search(r"\bImage: +(\S+)|FromDockerfile:", func[start.end():])[0].split()[-1]
                    if image.startswith(("lbImage(", "lbInstallGuest(", "appGuestImage(", "FromDockerfile")):
                        continue  # the test or its CI shard builds it
                    pulled += 1
                    self.assertRegex(func[:start.start()], r'\b(pullImage|budgetAfterPull)\(t, |"docker", "pull"', f"{path.name}: {func[:60]}")
        self.assertGreaterEqual(pulled, 5)

    def stand_ins(self, tmp, **scripts):
        for name, script in scripts.items():
            Path(tmp, name).write_text("#!/bin/sh\n" + script)
            Path(tmp, name).chmod(0o755)
        Path(tmp, "job").mkdir()
        return {**os.environ, "PATH": f"{tmp}:{os.environ['PATH']}", "RUNNER_TEMP": f"{tmp}/job"}

    def test_the_sign_in_drill_pulls_before_it_starts(self):
        with tempfile.TemporaryDirectory() as tmp:
            env = self.stand_ins(tmp, sleep="", docker=f"""echo "$*" >> {tmp}/calls
                case "$*" in *" pull "*) [ "$(grep -c ' pull ' {tmp}/calls)" -ge 3 ];; *" up "*) exit 9;; esac""")
            result = subprocess.run(["bash", str(ROOT / "test/sso-drill/run.sh")], env={**env, "DRILL_API_BIN": shutil.which("true")},
                                    capture_output=True, text=True)
            self.assertEqual(result.returncode, 9, result.stderr)
            calls = [line.rsplit("/compose.yaml ", 1)[1] for line in Path(tmp, "calls").read_text().splitlines()]
        self.assertEqual([call.split()[0] for call in calls[:4]], ["pull", "pull", "pull", "up"])
        services = yaml.safe_load((ROOT / "test/sso-drill/compose.yaml").read_text(encoding="utf-8"))["services"]
        for call in calls[:3]:
            self.assertRegex(call, r"^pull -q --policy missing ")  # one that is there needs no registry
            self.assertEqual(set(call.split()[4:]), {"postgres", *services})

    def test_govulncheck_is_the_one_this_job_installed(self):
        step = next(step for step in WORKFLOW["jobs"]["go-test"]["steps"] if step.get("name") == "govulncheck")
        with tempfile.TemporaryDirectory() as tmp:
            env = self.stand_ins(tmp, go=f"""case "$1" in env) echo {tmp}/other;; install) mkdir -p "$GOBIN" && cp {tmp}/new "$GOBIN/govulncheck";; esac""",
                                 new="echo new", govulncheck="echo old")
            result = subprocess.run(["bash", "-e", "-c", step["run"]], cwd=ROOT, env={**env, "GOBIN": f"{tmp}/runner"}, capture_output=True, text=True)
            self.assertEqual((result.stdout, Path(tmp, "runner").exists()), ("new\n", False), result.stderr)

    def test_what_tries_once_goes_through_the_helper(self):
        files = [*ROOT.glob(".github/workflows/*.yml"), ROOT / ".github/actions/bom-upstream/action.yml", ROOT / "images/packer/validate.sh"]
        found = 0
        for path in files:
            text = re.sub(r"\\\n\s*", "", path.read_text(encoding="utf-8"))
            for line in map(str.strip, text.splitlines()):
                if re.search(r"--download-db-only|helm repo add|helm dependency build|docker pull|packer init \.|go install|mod download", line) \
                        and not line.startswith("#"):
                    found += 1
                    self.assertRegex(line, r"^(run: |docker image inspect \S+ > /dev/null 2>&1 \|\| )?bash (\.\./)*\.github/scripts/retry\.sh ", path.name)
                    self.assertEqual("docker pull" in line, "image inspect" in line, line)  # one that is there needs no registry
        self.assertGreaterEqual(found, 20)

    def test_the_helper_tries_three_times_and_keeps_the_exit_code(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "sleep").write_text("#!/bin/sh\n")  # without the ten seconds
            Path(tmp, "sleep").chmod(0o755)
            for tool in ("bash", "wc"):  # and nothing else: also where there is no `timeout`
                Path(tmp, tool).symlink_to(shutil.which(tool))
            for good, code, tries, path in ((1, 0, 1, ""), (3, 0, 3, ""), (9, 7, 3, ""), (3, 0, 3, ":/usr/bin:/bin"), (9, 7, 3, ":/usr/bin:/bin")):
                Path(tmp, "n").write_text("")
                result = subprocess.run(["bash", str(ROOT / ".github/scripts/retry.sh"), "bash", "-c",
                                         f'echo "$1" >> {tmp}/n; [ $(wc -l < {tmp}/n) -ge {good} ] || exit 7', "x", "a b"],
                                        env={"PATH": tmp + path}, capture_output=True, text=True)
                self.assertEqual((result.returncode, Path(tmp, "n").read_text()), (code, "a b\n" * tries), result.stderr)
                self.assertEqual("::error" in result.stdout, code != 0)


def run_report(lines, *args):
    out = io.StringIO()
    code = report.main(list(args), io.StringIO("".join(line + "\n" for line in lines)), out)
    return code, out.getvalue()


def event(action, test="", elapsed=None, output=None, package="example.com/p", time=None):
    fields = {"Action": action, "Package": package}
    if time:
        fields["Time"] = time
    if test:
        fields["Test"] = test
    if elapsed is not None:
        fields["Elapsed"] = elapsed
    if output is not None:
        fields["Output"] = output
    return json.dumps(fields)


class ReportTests(unittest.TestCase):
    def test_a_failure_is_printed_when_it_happens(self):
        code, out = run_report([
            event("run", "TestA"), event("output", "TestA", output="    a_test.go:9: boom\n"),
            event("fail", "TestA", 0.15),
            event("run", "TestB"), event("output", "TestB", output="quiet\n"), event("pass", "TestB", 600.0),
            event("fail", elapsed=601.0),
        ])
        self.assertEqual(code, 1)
        self.assertLess(out.index("a_test.go:9: boom"), out.index("TestB"))
        self.assertIn("::error title=FAIL TestA::", out)
        self.assertNotIn("quiet", out)  # the output of a passing test stays hidden, as without -json
        slowest = out[out.index("20 slowest tests:"):]
        self.assertLess(slowest.index("TestB"), slowest.index("TestA"))

    def test_a_shard_that_matches_nothing_fails(self):
        code, out = run_report([event("output", output="testing: warning: no tests to run\n"), event("pass", elapsed=0.1)])
        self.assertEqual(code, 1)
        self.assertIn("No test passed", out)

    def test_a_skipped_expected_test_fails_the_shard(self):
        lines = [event("run", "TestLBApplianceUDP"),
                 event("output", "TestLBApplianceUDP", output="    lb_udp_test.go:190: no IPVS\n"),
                 event("skip", "TestLBApplianceUDP", 1.0),
                 event("run", "TestLBApplianceUDPChanges"), event("pass", "TestLBApplianceUDPChanges", 2.0),
                 event("pass", elapsed=3.0)]
        code, out = run_report(lines, "--expect", "TestLBApplianceUDP TestLBApplianceUDPChanges")
        self.assertEqual(code, 1)
        self.assertIn("TestLBApplianceUDP is in this job's expected list and it did not pass", out)
        self.assertIn("lb_udp_test.go:190: no IPVS", out)  # the reason of a skip is in the summary
        code, _ = run_report(lines[3:], "--expect", "TestLBApplianceUDPChanges")
        self.assertEqual(code, 0)

    def test_a_skipped_subtest_fails_an_expected_test(self):
        # The UDP tests skip inside their per-distribution subtests: the top-level test still says PASS.
        lines = [event("run", "TestLBApplianceUDP"), event("run", "TestLBApplianceUDP/debian:trixie"),
                 event("output", "TestLBApplianceUDP/debian:trixie", output="    lb_udp_test.go:196: no IPVS\n"),
                 event("skip", "TestLBApplianceUDP/debian:trixie", 0.5),
                 event("pass", "TestLBApplianceUDP", 0.6), event("pass", elapsed=1.0)]
        code, out = run_report(lines, "--expect", "TestLBApplianceUDP")
        self.assertEqual(code, 1)
        self.assertIn("TestLBApplianceUDP is in this job's expected list and a subtest of it skipped", out)
        self.assertIn("TestLBApplianceUDP/debian:trixie\n    lb_udp_test.go:196: no IPVS", out)
        self.assertEqual(run_report(lines)[0], 0)  # without --expect a skipped subtest is reported, not failed

    def test_a_skip_for_want_of_what_the_job_provides_fails(self):
        lines = [event("output", "TestA/sub", output="    a_test.go:1: set SOME_SOCKET to a socket\n"),
                 event("skip", "TestA/sub", 0.0), event("pass", "TestA", 0.1), event("pass", elapsed=1.0)]
        code, out = run_report(lines, "--no-skip", "SOME_SOCKET")
        self.assertEqual(code, 1)
        self.assertIn("TestA/sub skipped: needs SOME_SOCKET", out)
        self.assertEqual(run_report(lines, "--no-skip", "OTHER_SOCKET")[0], 0)

    def test_a_database_test_may_not_skip_for_any_reason(self):
        # t.SkipNow() and a reason that does not name the variable: the test is known by its code and its helpers' code.
        module = "github.com/mutex-solutions/proxcloud/"
        for folder, test, text in (("internal/cloud/s3meter", "TestCaptureOwnersTracksNativeMovesWithoutUsageLedger", "_TEST_POSTGRES"),
                                   ("internal/platform/project", "TestD7GuardedKeepRecovery", "KAMAJI_GPU_LEASE_TEST_SOCKET"),
                                   ("internal/platform/project", "TestGuardedDeleteNeedsEveryDiskOnRecord", "KAMAJI_GPU_LEASE_TEST_SOCKET")):
            for name in (test, test + "/sub"):
                for output in ([], [event("output", name, output="    a_test.go:1: not available\n", package=module + folder)]):
                    lines = [*output, event("skip", name, 0.0, package=module + folder), event("pass", "TestOther", 0.1)]
                    code, out = run_report(lines, "--no-skip", text)
                    self.assertEqual(code, 1, out)
                    self.assertIn(f"{name} skipped: needs {text}", out)
        # An optional test beside them still may, and no test may where --no-skip stands alone.
        lines = [event("skip", "TestStripeSmoke", 0.0, package=module + "internal/platform/payment"), event("pass", "TestOther", 0.1)]
        self.assertEqual(run_report(lines, "--no-skip", "_TEST_POSTGRES")[0], 0)
        self.assertEqual(run_report(lines)[0], 0)
        code, out = run_report(lines, "--no-skip")
        self.assertEqual(code, 1)
        self.assertIn("TestStripeSmoke skipped: no test of this job may skip", out)

    def test_a_test_takes_its_wall_time(self):
        # The parent of parallel subtests reports an Elapsed of about 0; its subtests ran for ten minutes.
        code, out = run_report([
            event("run", "TestLBApplianceUDPStopStart", time="2026-12-02T18:16:00.123456789Z"),
            event("pass", "TestLBApplianceUDPStopStart", 0.0, time="2026-12-02T18:26:00.123456789Z"),
            event("run", "TestQuick", time="2026-12-02T18:26:00Z"), event("pass", "TestQuick", 1.0, time="2026-12-02T18:26:01Z"),
            event("pass", elapsed=601.0),
        ])
        self.assertEqual(code, 0)
        self.assertIn("600.0s  pass  example.com/p TestLBApplianceUDPStopStart", out)

    def test_a_package_that_dies_prints_its_running_tests(self):
        code, out = run_report([
            event("run", "TestSlow"), event("output", "TestSlow", output="started\n"),
            event("output", output="panic: test timed out after 17m0s\n"), event("fail", elapsed=1020.0),
        ])
        self.assertEqual(code, 1)
        self.assertIn("panic: test timed out", out)
        self.assertIn("started", out)

    def test_a_build_failure_fails(self):
        code, out = run_report([
            '{"ImportPath":"example.com/p","Action":"build-output","Output":"p.go:1: syntax error\\n"}',
            '{"ImportPath":"example.com/p","Action":"build-fail"}',
            event("run", "TestOther", package="example.com/q"), event("pass", "TestOther", 1.0, package="example.com/q"),
        ])
        self.assertEqual(code, 1)
        self.assertIn("syntax error", out)


if __name__ == "__main__":
    unittest.main(verbosity=2)
