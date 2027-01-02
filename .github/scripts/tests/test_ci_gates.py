#!/usr/bin/env python3
"""The required checks and the merge queue: each gate judges every job of its workflow, a merge queue run publishes
nothing and opens no issue, the disarm workflow checks nothing out, and bom-verify.yml runs --release on
a release pull request without becoming a check the queue could wait for. A release line (release/vX.Y) is checked
as main is, and writes no cache; release-base.yml judges the base of a pull request into a line, after a change of
the base too. The daily scan of main starts the scan of the newest line, and a chart version that is published is
never replaced (publish_chart.sh, run here with a fake helm).

Uses the installer lane's Python/PyYAML; no network, no GitHub API.
"""
import importlib.util
from pathlib import Path
import json
import re
import shutil
import subprocess
import tarfile
import tempfile
import unittest

import yaml

ROOT = Path(__file__).resolve().parents[3]
spec = importlib.util.spec_from_file_location("ci_changes", ROOT / ".github/scripts/ci_changes.py")
ci = importlib.util.module_from_spec(spec)
spec.loader.exec_module(ci)


def workflow(name):
    data = yaml.safe_load((ROOT / ".github/workflows" / name).read_text(encoding="utf-8"))
    data["on"] = data.pop(True)  # YAML 1.1 reads the key `on` as True
    return data


def needs_of(job):
    needs = job.get("needs", [])
    return [needs] if isinstance(needs, str) else needs


# workflow -> (its required check, the jobs that come after the gate and judge nothing of a change: they report on
# it, or on the release the tag published).
# The branches whose red nightly run or failed full scan opens an issue: main and the release lines.
ISSUE_BRANCHES = "(github.ref == 'refs/heads/main' || startsWith(github.ref, 'refs/heads/release/'))"

GATES = {
    "test.yml": ("test-gate", {"nightly-issue", "forward-notice"}),
    "docker.yml": ("docker-gate", {"release-issues", "publish-update"}),
    "security-scan.yml": ("security-gate", {"full-scan-issue", "render-comment", "comment", "scan-release-line"}),
}


class GateWiringTests(unittest.TestCase):
    def test_every_job_is_judged_by_its_gate(self):
        # ci_changes.gate judges only the jobs in `needs`: a job left out (a new shard, a new test job) would be
        # outside the required check, and nobody would notice. A job may stay out only when it comes after the gate.
        for name, (gate, after) in GATES.items():
            with self.subTest(workflow=name):
                jobs = workflow(name)["jobs"]
                self.assertEqual(jobs[gate]["if"], "always()")
                self.assertEqual(jobs[gate].get("name"), gate)
                self.assertEqual(set(needs_of(jobs[gate])), set(jobs) - {gate} - after,
                                 f"{name}: every job but {sorted(after)} must be in the `needs` of {gate}")
                for job in after:
                    self.assertIn(gate, needs_of(jobs[job]), f"{name}: {job} must come after {gate}")
                runs = [step for step in jobs[gate]["steps"] if "run" in step]
                self.assertEqual([step["run"] for step in runs], ["python3 .github/scripts/ci_changes.py gate"])
                self.assertEqual(runs[0]["env"], {"NEEDS": "${{ toJSON(needs) }}"})

    def test_mail_guest_must_pass_when_its_inputs_change(self):
        jobs = workflow("test.yml")["jobs"]
        self.assertIn("mail-guest", needs_of(jobs["test-gate"]))
        self.assertEqual(jobs["changes"]["outputs"]["mail_guest"], "${{ steps.classify.outputs.mail_guest }}")
        for path, selected in (("apps/mail/mailbox/apply", True), ("web/client/src/main.tsx", False)):
            changes = {"result": "success", "outputs": ci.classify([path])}
            for result in ("success", "failure", "cancelled", "skipped"):
                ok, _ = ci.gate({"changes": changes, "mail-guest": {"result": result}})
                self.assertEqual(ok, result == "success" or (result == "skipped" and not selected), (path, result))

    def test_network_drills_run_their_self_tests_without_a_lab(self):
        steps = workflow("test.yml")["jobs"]["installer"]["steps"]
        for drill in ("peering-drill", "reverse-dns-drill"):
            with self.subTest(drill=drill):
                self.assertEqual(ci.classify([f"test/{drill}/drill.py"])["installer"], "true")
                self.assertIn(f"python3 -m unittest discover -s test/{drill} -p 'test_*.py' -v",
                              [step.get("run") for step in steps if "if" not in step])

    def test_a_lint_warning_in_a_console_fails_its_job(self):
        steps = [step.get("run") for step in workflow("test.yml")["jobs"]["spa-smoke"]["steps"]]
        self.assertIn("npm run lint", steps)
        for app in ("client", "admin"):
            with self.subTest(app=app):
                scripts = json.loads((ROOT / "web" / app / "package.json").read_text(encoding="utf-8"))["scripts"]
                self.assertIn("--deny-warnings", scripts["lint"].split())

    def test_changes_says_for_every_gated_job_whether_it_had_to_run(self):
        # Each job of `needs` has an output of `changes` under its name (- as _), and that output is what the job
        # runs by: its `if` reads it, or the job has no `if` and the output is the literal 'true' (it always runs).
        for name, (gate, _) in GATES.items():
            jobs = workflow(name)["jobs"]
            outputs = jobs["changes"]["outputs"]
            self.assertIn("reason", outputs, name)
            for job in set(needs_of(jobs[gate])) - {"changes"}:
                with self.subTest(workflow=name, job=job):
                    key = job.replace("-", "_")
                    self.assertIn(key, outputs, f"{name}: `changes` has no output {key} for {job}")
                    condition = jobs[job].get("if")
                    if condition is None:
                        self.assertEqual(outputs[key], "true", f"{name}: {job} always runs, so its output is 'true'")
                    else:
                        self.assertIn(f"needs.changes.outputs.{key}", condition)
                        self.assertIn("changes", needs_of(jobs[job]))

    def test_the_docker_outputs_are_the_conditions_they_replace(self):
        jobs = workflow("docker.yml")["jobs"]
        outputs = jobs["changes"]["outputs"]
        self.assertEqual(outputs["build"], "${{ (github.ref_type == 'tag' || github.event_name == 'workflow_dispatch' || "
                                           "(github.event_name == 'push' && steps.filter.outputs.build == 'true')) && "
                                           "steps.classify.outputs.images != '[]' }}")
        self.assertEqual(outputs["build_check"], "${{ (github.event_name == 'pull_request' || github.event_name == "
                                                 "'merge_group') && steps.classify.outputs.images != '[]' }}")
        self.assertEqual(jobs["build-check"]["if"], "needs.changes.outputs.build_check == 'true'")
        # `changes` may run on our own runners, so the jobs that write name their events themselves.
        self.assertEqual(jobs["build"]["if"], "(github.event_name == 'push' || github.event_name == 'workflow_dispatch') && "
                                              "needs.changes.outputs.build == 'true'")
        self.assertEqual(outputs["release"], "${{ github.event_name == 'push' && github.ref_type == 'tag' }}")
        self.assertEqual(jobs["release"]["if"], "github.event_name == 'push' && github.ref_type == 'tag' && "
                                                "needs.changes.outputs.release == 'true'")
        for job in ("attest", "tag_images"):
            self.assertEqual(outputs[job], outputs["release"])  # the same push of a tag, which the job names itself too
            self.assertEqual(jobs[job.replace("_", "-")]["if"], "github.event_name == 'push' && github.ref_type == 'tag' && "
                                                                f"needs.changes.outputs.{job} == 'true'")
        self.assertNotIn("if", jobs["bom-verify"])  # always runs: `build` needs it

    def test_a_push_that_changes_a_published_dockerfile_builds_the_images(self):
        jobs = workflow("docker.yml")["jobs"]
        script = next(step["run"] for step in jobs["changes"]["steps"] if step.get("id") == "filter")
        pattern = re.search(r"grep -qE '([^']+)'", script).group(1)
        for leg in jobs["build"]["strategy"]["matrix"]["include"]:
            path = leg["dockerfile"]
            self.assertEqual(subprocess.run(["grep", "-qE", pattern], input=path, text=True).returncode, 0, path)

    def test_a_pull_request_builds_and_scans_an_image_as_the_publishing_job_does(self):
        jobs = workflow("docker.yml")["jobs"]
        build, check = jobs["build"], jobs["build-check"]
        for key in ("env", "defaults"):
            self.assertEqual(check[key], build[key], key)
        # `build` never runs on a pull request, so its list is every published image, written out: a list from `changes`
        # could be the word of a machine that is not GitHub's.
        self.assertEqual(build["strategy"], {"fail-fast": False, "matrix": {"include": json.loads(
            ci.classify([".github/workflows/docker.yml"])["images"])}})
        self.assertEqual(len(build["strategy"]["matrix"]["include"]), len([name for *_, name in ci.IMAGES.values() if name]))
        self.assertEqual(check["strategy"], {"fail-fast": False, "matrix": {
            "include": "${{ fromJSON(needs.changes.outputs.images) }}"}})
        self.assertEqual(check["permissions"], {"contents": "read"})
        ours = {"The built image has no update check key"}
        theirs = {"Derive the update check key of this release", "Check the update check key of the built image",
                  "Log in to ghcr.io", "Push the scanned image", "Record the digest of the release image"}
        self.assertEqual([step for step in check["steps"] if step.get("name") not in ours],
                         [step for step in build["steps"] if step.get("name") not in theirs])
        self.assertEqual(len(build["steps"]) - len(check["steps"]), len(theirs) - len(ours))

    def test_the_gate_judges_docker_and_test_outputs(self):
        # The gate of docker.yml on a docs-only pull request: no image to build, no tag.
        out = ci.classify(["docs/install.md"])
        needs = {"changes": {"result": "success", "outputs": {"reason": out["reason"], "images": out["images"],
                                                              "bom_verify": "true", "build": "false", "build_check": "false",
                                                              "attest": "false", "tag_images": "false", "release": "false"}},
                 "bom-verify": {"result": "success"}, "build": {"result": "skipped"},
                 "build-check": {"result": "skipped"}, "attest": {"result": "skipped"},
                 "tag-images": {"result": "skipped"}, "release": {"result": "skipped"}}
        self.assertTrue(ci.gate(needs)[0])
        for job, result in (("build", "failure"), ("build-check", "failure"), ("bom-verify", "skipped"), ("attest", "failure"),
                            ("tag-images", "failure"), ("release", "cancelled")):
            bad = {**needs, job: {"result": result}}
            self.assertFalse(ci.gate(bad)[0], (job, result))
        for job in ("build", "build_check", "attest", "tag_images"):  # it had to run, and it was skipped
            asked = {**needs["changes"], "outputs": {**needs["changes"]["outputs"], job: "true"}}
            self.assertFalse(ci.gate({**needs, "changes": asked})[0], job)
        # test.yml on a pull request that touches only internal/platform: go-guest runs with go-test, so a skipped
        # go-guest fails the gate.
        out = ci.classify(["internal/platform/project/e2b.go"])
        outputs = {key: out[key] for key in ("go_test", "go_guest", "installer", "spa_smoke", "reason")}
        outputs.update(go_platform=out["go_test"], go_integration=out["go_test"], rebrand_gate="true")
        needs = {"changes": {"result": "success", "outputs": outputs},
                 **{job: {"result": "success"} for job in ("go-test", "go-integration", "go-guest",
                                                           "go-platform", "installer", "rebrand-gate")},
                 "spa-smoke": {"result": "skipped"}}
        self.assertEqual((outputs["go_test"], outputs["go_guest"]), ("true", "true"))
        self.assertTrue(ci.gate(needs)[0])
        self.assertFalse(ci.gate({**needs, "rebrand-gate": {"result": "skipped"}})[0])
        self.assertFalse(ci.gate({**needs, "go-guest": {"result": "skipped"}})[0])
        self.assertFalse(ci.gate({**needs, "go-integration": {"result": "skipped"}})[0])


class MergeQueueTests(unittest.TestCase):
    def test_every_workflow_of_a_required_check_runs_in_the_queue(self):
        for name in GATES:
            with self.subTest(workflow=name):
                on = workflow(name)["on"]
                self.assertEqual(on["merge_group"], {"types": ["checks_requested"]})
                # A `paths` filter would leave a required check waiting on a change it does not match.
                for event, config in on.items():
                    self.assertNotIn("paths", config or {}, f"{name}: {event}")
                    self.assertNotIn("paths-ignore", config or {}, f"{name}: {event}")
                changes = workflow(name)["jobs"]["changes"]
                env = next(step["env"] for step in changes["steps"] if step.get("id") == "classify")
                self.assertEqual(env["BASE_SHA"], "${{ github.event.pull_request.base.sha || github.event.merge_group.base_sha }}")
                self.assertEqual(env["HEAD_SHA"], "${{ github.event.pull_request.head.sha || github.event.merge_group.head_sha }}")

    def test_bom_verify_is_never_a_required_check(self):
        # It has a `paths` filter, so on most pull requests it reports nothing: as a required check it would hold
        # them for ever. It has no merge_group trigger, and no gate needs it.
        on = workflow("bom-verify.yml")["on"]
        self.assertIn("paths", on["pull_request"])
        self.assertNotIn("merge_group", on)
        for name, (gate, _) in GATES.items():
            self.assertNotIn("bom-verify.yml", str(workflow(name)["jobs"][gate]))

    def test_a_merge_queue_run_publishes_nothing_and_opens_no_issue(self):
        # docker.yml: the registry login and the push run on `push` and `workflow_dispatch` only; the build cache
        # is written on main only; the Release on a tag push only.
        docker = workflow("docker.yml")["jobs"]
        push_only = "github.event_name == 'push' || github.event_name == 'workflow_dispatch'"
        for step in docker["build"]["steps"]:
            text = str(step)
            if "docker push" in text or "login-action" in text:
                self.assertEqual(step.get("if"), push_only, step.get("name"))
            if "cache-to" in step.get("with", {}):
                self.assertTrue(step["with"]["cache-to"].startswith("${{ github.ref == 'refs/heads/main' && "))
        self.assertEqual(docker["changes"]["outputs"]["release"], "${{ github.event_name == 'push' && github.ref_type == 'tag' }}")
        # security-scan.yml: the issue needs main or a release line (a queue run's ref is
        # refs/heads/gh-readonly-queue/...), the comments a pull_request event.
        scan = workflow("security-scan.yml")["jobs"]
        self.assertEqual(scan["full-scan-issue"]["if"], "always() && github.event_name != 'pull_request' && "
                         + ISSUE_BRANCHES + " && needs.security-gate.result == 'failure'")
        for job in ("render-comment", "comment"):
            self.assertIn("github.event_name == 'pull_request'", scan[job]["if"])
        # The start of the release line's scan: on the schedule of main only.
        self.assertEqual(scan["scan-release-line"]["if"], "${{ !cancelled() && github.event_name == 'schedule' && "
                         "github.ref == 'refs/heads/main' }}")
        # test.yml: the only job with a write token is the nightly issue, on a nightly run of main or of a release
        # line only (schedule, or started by hand); the guest image cache is written on a push to main only.
        test = workflow("test.yml")["jobs"]
        self.assertEqual(test["nightly-issue"]["if"], "always() && (github.event_name == 'schedule' || "
                         "github.event_name == 'workflow_dispatch') && " + ISSUE_BRANCHES + " && "
                         "needs.test-gate.result != 'success'")
        writers = {name for name, job in test.items() if "write" in str(job.get("permissions", {}))}
        self.assertEqual(writers, {"nightly-issue"})
        self.assertEqual(workflow("test.yml")["permissions"], {"contents": "read"})
        for step in test["go-guest"]["steps"]:
            if "cache-to" in step.get("with", {}):
                self.assertTrue(step["with"]["cache-to"].startswith(
                    "${{ github.event_name == 'push' && github.ref == 'refs/heads/main' && "))
        # Any other job with a write permission in the three workflows would need a look here.
        for name in GATES:
            for job_name, job in workflow(name)["jobs"].items():
                if "write" in str(job.get("permissions", {})):
                    self.assertIn(job_name, {"nightly-issue", "build", "attest", "tag-images", "release", "release-issues", "publish-update",
                                             "full-scan-issue", "comment", "scan-release-line"},
                                  f"{name}: {job_name} writes; show here that a merge queue run cannot reach it")

    def test_the_nightly_issue_names_the_verdict_the_tag_gate_reads(self):
        step = workflow("test.yml")["jobs"]["nightly-issue"]["steps"][0]
        self.assertNotIn("uses", step)
        self.assertIn("triage-verdict: ${RUN_ID} <", step["run"])  # the line release_policy.py nightly reads
        self.assertIn("A run started by hand never clears a red one", step["run"])
        self.assertIn('gh issue comment "$number"', step["run"])
        self.assertNotIn("${{", step["run"])


class ReleaseIssuesTests(unittest.TestCase):
    def test_the_issues_are_written_after_the_release_and_block_nothing(self):
        jobs = workflow("docker.yml")["jobs"]
        job = jobs["release-issues"]
        # Only when this run published the Release (a tag push: `release` runs on nothing else, so a pull request
        # and a merge queue run never reach it), and after the gate: no job waits for it.
        self.assertEqual(job["if"], "${{ !cancelled() && needs.release.result == 'success' }}")
        self.assertEqual(set(needs_of(job)), {"release", "docker-gate"})
        self.assertEqual(jobs["release"]["if"], "github.event_name == 'push' && github.ref_type == 'tag' && "
                                                "needs.changes.outputs.release == 'true'")
        for name, other in jobs.items():
            self.assertNotIn("release-issues", needs_of(other), name)
        # The one token of the workflow that writes issues, and it writes nothing else.
        self.assertEqual(job["permissions"], {"contents": "read", "issues": "write"})
        for name, other in jobs.items():
            if name != "release-issues":
                self.assertNotIn("issues", [key for key, value in other.get("permissions", {}).items()
                                            if value == "write"], name)
        checkout, comment = job["steps"]
        self.assertEqual(checkout["with"], {"fetch-depth": 0, "persist-credentials": False})  # history and tags
        self.assertEqual(comment["run"], "python3 .github/scripts/release_issue_comments.py")
        self.assertEqual(comment["env"], {"GH_TOKEN": "${{ github.token }}"})
        self.assertNotIn("continue-on-error", str(job))  # a failure is a red run
        # The script's tests run where the other script tests run.
        installer = next(step for step in workflow("test.yml")["jobs"]["installer"]["steps"]
                         if step.get("name") == "Check the installer")
        self.assertIn(".venv/bin/python ../.github/scripts/tests/test_release_issue_comments.py", installer["run"])


class PublishUpdateTests(unittest.TestCase):
    def test_a_stable_release_tells_the_update_service_after_the_gate_and_blocks_nothing(self):
        jobs = workflow("docker.yml")["jobs"]
        job = jobs["publish-update"]
        self.assertEqual(job["if"], "${{ !cancelled() && needs.release.result == 'success' && !contains(github.ref_name, '-') }}")
        self.assertEqual(set(needs_of(job)), {"release", "docker-gate"})
        for name, other in jobs.items():
            self.assertNotIn("publish-update", needs_of(other), name)
        self.assertEqual(job["permissions"], {"actions": "write"})
        step, = job["steps"]
        self.assertNotIn("${{", step["run"])
        self.assertIn("gh workflow run publish-update.yml ", step["run"])
        self.assertIn(" --ref main ", step["run"])  # the service takes a version from this file on main only

    def announce(self, version, release, rollback="false"):
        (step,) = workflow("publish-update.yml")["jobs"]["publish"]["steps"]
        with tempfile.TemporaryDirectory() as tmp:
            log = Path(tmp, "log")
            log.write_text("")
            result = run_with_fakes(step["run"], {"curl": FAKE_CURL}, {
                "FAKE_LOG": str(log), "FAKE_RELEASE": json.dumps(release) if release else "", "VERSION": version,
                "CHANNEL": "stable", "ROLLBACK": rollback, "SERVICE": "https://service", "GH_TOKEN": "job-token",
                "GITHUB_API_URL": "https://api", "GITHUB_REPOSITORY": "o/r", "GITHUB_RUN_ID": "1",
                "ACTIONS_ID_TOKEN_REQUEST_URL": "https://identity?x=1", "ACTIONS_ID_TOKEN_REQUEST_TOKEN": "t"})
            return result, log.read_text().splitlines()

    def test_only_a_published_stable_release_is_announced(self):
        good = {"tag_name": "v1.4.0", "draft": False, "prerelease": False}
        for rollback in ("false", "true"):
            result, calls = self.announce("1.4.0", good, rollback)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertEqual(calls, ["https://api/repos/o/r/releases/tags/v1.4.0 Authorization: Bearer job-token",
                                     "https://identity?x=1&audience=https://updates.mutex.solutions Authorization: bearer t",
                                     "PUT https://service/release", "https://service/latest?channel=stable&run=1"])
        for release in (None, {**good, "draft": True}, {**good, "prerelease": True}, {**good, "tag_name": "v1.4.1"}, {}, []):
            with self.subTest(release=release):
                result, calls = self.announce("1.4.0", release, "true")
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn("::error::v1.4.0 is not a published stable GitHub Release", result.stdout)
                self.assertEqual(len(calls), 1, calls)  # no identity token is asked for, and nothing is sent
        for version in ("1.4.0-rc.1", "v1.4.0", "1.4", "01.4.0", "1.4.0/../v1.3.0", "1.4.0\n", ""):
            with self.subTest(version=version):
                result, calls = self.announce(version, good)
                self.assertEqual((result.returncode, calls), (1, []), result.stderr)


class ReleaseLineTests(unittest.TestCase):
    def test_every_workflow_that_checks_pull_requests_into_main_checks_them_into_a_release_line(self):
        # A workflow whose pull_request filter names main only reports nothing on a pull request into release/vX.Y:
        # it would merge unchecked, or wait for ever for a required check.
        checked = []
        for path in sorted((ROOT / ".github/workflows").glob("*.yml")):
            on = workflow(path.name)["on"]
            branches = (on.get("pull_request") or {}).get("branches") if isinstance(on, dict) else None
            if branches and path.name != "release-base.yml":  # it judges pull requests into a line only (below)
                self.assertEqual(branches, ["main", "release/**"], path.name)
                checked.append(path.name)
        self.assertEqual(len(checked), 14, checked)
        self.assertLessEqual(set(GATES) | {"bom-verify.yml", "helm.yml", "migration-tool.yml"}, set(checked))

    def test_a_merge_into_a_release_line_is_tested_built_and_scanned_and_writes_no_cache(self):
        for name in GATES:
            self.assertEqual(workflow(name)["on"]["push"]["branches"], ["main", "release/**"], name)
        # The template and export images are built from main only; a line pins their digests.
        for name in ("sandbox-templates.yml", "vm-templates.yml", "vm-export-tools.yml"):
            self.assertEqual(workflow(name)["on"]["push"]["branches"], ["main"], name)
        # A cache entry written by a line is read by that line only and counts against the 10 GB of main's.
        seen = 0
        for path in sorted((ROOT / ".github/workflows").glob("*.yml")):
            for line in path.read_text(encoding="utf-8").splitlines():
                if "cache-to:" in line and not line.lstrip().startswith("#"):
                    seen += 1
                    self.assertIn("github.ref == 'refs/heads/main' && ", line, path.name)
        self.assertEqual(seen, 6)  # release image cache and five guest images

    def test_the_issues_of_a_red_run_name_their_branch(self):
        for name, job, title in (("test.yml", "nightly-issue", "test: the nightly run of ${{ github.ref_name }} fails"),
                                 ("security-scan.yml", "full-scan-issue",
                                  "security-scan: the full scan of ${{ github.ref_name }} fails")):
            step = workflow(name)["jobs"][job]["steps"][0]
            self.assertEqual(step["env"]["TITLE"], title)  # one open issue per branch; main's title is unchanged
            self.assertIn("\\`${GITHUB_REF_NAME}\\` failed", step["run"])
            self.assertNotIn("${{", step["run"])
            self.assertNotIn("main", step["run"].replace("maintainer", ""))

    def test_a_red_run_is_reported_only_in_the_bots_own_issue(self):
        for name, job in (("test.yml", "nightly-issue"), ("security-scan.yml", "full-scan-issue")):
            step, title = workflow(name)["jobs"][job]["steps"][0], "the run of main fails"
            for found, wanted in (([{"number": 7, "title": title}], "comment 7"),
                                  ([{"number": 8, "title": title + " again"}, {"number": 7, "title": title}], "comment 7"),
                                  ([{"number": 8, "title": title + " again"}], "create --title"), ([], "create --title")):
                with self.subTest(workflow=name, found=found), tempfile.TemporaryDirectory() as tmp:
                    log = Path(tmp, "log")
                    result = run_with_fakes(step["run"], {"gh": FAKE_GH_ISSUE}, {
                        "FAKE_ISSUES": json.dumps(found), "FAKE_LOG": str(log), "TITLE": title, "RUN_URL": "u", "RUN_ID": "1",
                        "GITHUB_REF_NAME": "main", "GITHUB_SHA": "a" * 40, "GITHUB_EVENT_NAME": "schedule"})
                    self.assertEqual(result.returncode, 0, result.stderr)
                    listed, written = log.read_text().splitlines()
                    self.assertIn(" --app github-actions ", listed)  # an issue of anybody else is not even read
                    self.assertTrue(written.startswith("issue " + wanted), written)

    def test_a_pull_request_into_a_line_is_refused_when_its_head_carries_commits_of_main(self):
        # The job of test-gate's `needs` (GateWiringTests) that runs release_policy.py base on every event, with the
        # full history; the script passes whatever is not a pull request into a line.
        job = workflow("test.yml")["jobs"]["base-check"]
        self.assertNotIn("if", job)
        self.assertEqual(job["steps"][0]["with"], {"fetch-depth": 0, "persist-credentials": False})
        self.assertEqual(job["steps"][1]["run"], "python3 .github/scripts/release_policy.py base")
        self.assertEqual(job["steps"][1]["env"], {"BASE_REF": "${{ github.base_ref }}",
                                                  "BASE_SHA": "${{ github.event.pull_request.base.sha }}",
                                                  "HEAD_SHA": "${{ github.event.pull_request.head.sha }}"})


    def test_a_new_line_is_judged_at_its_cut_and_the_notice_of_main_judges_nothing(self):
        jobs = workflow("test.yml")["jobs"]
        # The cut: one more step of base-check, so of test-gate, on the push that creates a release branch only.
        # A pull request never runs it, so no required check of a pull request can turn red by it.
        cut = jobs["base-check"]["steps"][2]
        self.assertEqual(len(jobs["base-check"]["steps"]), 3)
        self.assertEqual(cut["if"], "github.event_name == 'push' && github.event.created && "
                                    "startsWith(github.ref, 'refs/heads/release/')")
        self.assertEqual(cut["run"], "python3 .github/scripts/release_policy.py older")
        self.assertNotIn("continue-on-error", cut)
        # The notice: after the gate and in no `needs` (GateWiringTests), for main only, with the workflow's read
        # token, and its failure fails nothing. The script exits 0 whatever it finds (test_release_policy.py).
        notice = jobs["forward-notice"]
        self.assertEqual(notice["if"], "${{ !cancelled() && ((github.event_name == 'pull_request' && "
                                       "github.base_ref == 'main') || (github.event_name == 'push' && "
                                       "github.ref == 'refs/heads/main')) }}")
        self.assertIs(notice["continue-on-error"], True)
        self.assertEqual(needs_of(notice), ["test-gate"])
        self.assertNotIn("permissions", notice)
        self.assertEqual(notice["steps"][0]["with"], {"fetch-depth": 0, "persist-credentials": False})
        self.assertEqual([step.get("run") for step in notice["steps"][1:]],
                         ["python3 .github/scripts/release_policy.py notice"])
        for name, job in jobs.items():
            self.assertNotIn("forward-notice", needs_of(job), name)


class ReleaseBaseTests(unittest.TestCase):
    """release-base.yml: the base check under a check name of its own, started by a change of the base too."""

    def setUp(self):
        self.flow = workflow("release-base.yml")
        self.job = self.flow["jobs"]["release-base-check"]

    def test_it_starts_on_a_change_of_the_base_and_only_for_a_pull_request_into_a_line(self):
        # `edited` is the event of a base change. A run against main gives no result under this name, so the
        # required check holds a pull request moved to a line until a run against a line reports. pull_request
        # only: a read token, no secret, and no pull_request_target.
        self.assertEqual(self.flow["on"], {"pull_request": {"branches": ["release/**"],
                                                            "types": ["opened", "synchronize", "reopened", "edited"]}})
        self.assertEqual(self.flow["permissions"], {"contents": "read"})
        self.assertEqual(self.flow["concurrency"], {"group": "release-base-${{ github.event.pull_request.number }}",
                                                    "cancel-in-progress": True})

    def test_its_one_job_has_the_required_name_and_is_never_skipped(self):
        # The ruleset of the release lines names the check `release-base-check`: a renamed job would leave every
        # pull request into a line waiting. A skipped job passes a required check, so nothing may skip this one.
        self.assertEqual(list(self.flow["jobs"]), ["release-base-check"])
        self.assertEqual(self.job["name"], "release-base-check")
        for key in ("if", "needs", "permissions", "continue-on-error", "strategy"):
            self.assertNotIn(key, self.job)
        for step in self.job["steps"]:
            self.assertNotIn("if", step)
            self.assertNotIn("continue-on-error", step)

    def test_it_runs_the_check_of_test_yml_and_refuses_a_base_that_is_no_line(self):
        ours, theirs = self.job["steps"], workflow("test.yml")["jobs"]["base-check"]["steps"]
        self.assertEqual(len(ours), 2)
        self.assertEqual(ours[0], theirs[0])  # the same checkout: full history, no credentials kept
        self.assertEqual(ours[1]["env"], theirs[1]["env"])
        self.assertNotIn("${{", ours[1]["run"], "event values go through env, never into the script")
        lines = [line.strip() for line in ours[1]["run"].strip().splitlines()]
        self.assertEqual(lines[-1], theirs[1]["run"])
        # release_policy.py passes a base that is no release line; under this name that would read as judged.
        self.assertEqual(lines[:2], ['case "$BASE_REF" in', "release/*) ;;"])
        self.assertRegex(lines[2], r"^\*\) echo \"::error::.*\"; exit 1 ;;$")
        self.assertEqual(lines[3], "esac")

    def test_no_gate_workflow_starts_on_edited(self):
        # With `edited` there, a title edit would start the whole run again, or put skipped jobs over a red gate.
        for name in GATES:
            self.assertNotIn("types", workflow(name)["on"]["pull_request"], name)


class DisarmTests(unittest.TestCase):
    def setUp(self):
        self.flow = workflow("disarm.yml")
        self.steps = self.flow["jobs"]["disarm"]["steps"]

    def test_runs_on_every_new_head_with_a_minimal_token_and_no_checkout(self):
        # pull_request, not pull_request_target: GitHub restricts pull_request_target on public repositories.
        self.assertEqual(self.flow["on"], {"pull_request": {"types": ["synchronize"]}})
        self.assertEqual(self.flow["permissions"], {"pull-requests": "write"})
        self.assertEqual(list(self.flow["jobs"]), ["disarm"])
        self.assertNotIn("permissions", self.flow["jobs"]["disarm"])
        self.assertNotIn("if", self.flow["jobs"]["disarm"])  # Dependabot and forks included
        for step in self.steps:
            self.assertNotIn("uses", step, "no action, no checkout: nothing of the pull request runs here")
            self.assertNotRegex(step.get("run", ""), r"\bgit\b", "no clone or checkout in the script either")
            self.assertNotIn("${{", step.get("run", ""), "event values go through env, never into the script")

    def test_disables_auto_merge_leaves_the_queue_and_comments_once(self):
        run = self.steps[0]["run"]
        self.assertIn('gh pr merge "$NUMBER" --disable-auto', run)
        self.assertIn("dequeuePullRequest", run)
        self.assertEqual(run.count("gh pr comment"), 1)
        self.assertLess(run.index("--disable-auto"), run.index("gh pr comment"))
        self.assertIn("nothing to do", run)  # a pull request that is not armed gets no comment
        self.assertEqual(self.steps[0]["env"]["NUMBER"], "${{ github.event.pull_request.number }}")


class BomVerifyReleaseTests(unittest.TestCase):
    def test_a_release_bom_is_verified_with_release_before_the_tag(self):
        step = next(s for s in workflow("bom-verify.yml")["jobs"]["bom-verify"]["steps"]
                    if "bom_verify.py --release\n" in s.get("run", ""))
        pattern = re.search(r"grep -qE '([^']+)' deploy/platform/platform-bom\.yaml", step["run"]).group(1)
        with tempfile.TemporaryDirectory() as tmp:
            bom = Path(tmp, "bom.yaml")
            for line, dev in (("release: 0.13.0-dev", True), ('release: "0.14.0-dev"   # main', True),
                              ("release: 0.13.0-rc.2", False), ("release: 0.13.0", False),
                              ("release: 0.13.0-devx", False), ("release: 0.13.0-rc.1-dev", False),
                              ("  release: 0.13.0-dev", False)):
                bom.write_text("schemaVersion: 1\n" + line + "\n", encoding="utf-8")
                matched = subprocess.run(["grep", "-qE", pattern, str(bom)]).returncode == 0
                self.assertEqual(matched, dev, line)  # only a plain -dev release skips --release
        self.assertEqual((ROOT / "deploy/platform/platform-bom.yaml").read_text(encoding="utf-8").count("\nrelease: "), 1)
        self.assertNotIn("if", step)


class BomUpstreamTests(unittest.TestCase):
    """The daily check of the upstream versions: main and the newest line, one issue, one job that may write."""

    def setUp(self):
        self.flow = workflow("bom-upstream.yml")
        self.jobs = self.flow["jobs"]
        self.action = yaml.safe_load((ROOT / ".github/actions/bom-upstream/action.yml").read_text(encoding="utf-8"))

    def test_only_the_issue_job_writes_and_only_for_main(self):
        self.assertEqual(self.flow["permissions"], {"contents": "read"})
        self.assertEqual({name for name, job in self.jobs.items() if "permissions" in job}, {"issue"})
        issue = self.jobs["issue"]
        self.assertEqual(issue["permissions"], {"issues": "write"})
        self.assertTrue(issue["if"].startswith("always() && github.ref == 'refs/heads/main' && "))
        self.assertEqual([step["uses"].split("@")[0] for step in issue["steps"] if "uses" in step], ["actions/download-artifact"])
        self.assertEqual(self.flow["on"]["push"]["branches"], ["release/**"])
        self.assertEqual(set(self.flow["on"]), {"schedule", "workflow_dispatch", "push"})
        for steps in (*(job["steps"] for job in self.jobs.values()), self.action["runs"]["steps"]):
            for step in steps:
                if step.get("uses", "").startswith("./"):
                    self.assertEqual(step["uses"], "./.github/actions/bom-upstream")
                    continue
                self.assertNotIn("${{", step.get("run", ""), "event values go through env, never into the script")
                self.assertRegex(step.get("uses", "x@" + "a" * 40), r"@[0-9a-f]{40}$")
                if step.get("uses", "").startswith("actions/checkout@"):
                    self.assertIs(step["with"]["persist-credentials"], False)

    def test_what_makes_the_release_line_run_is_what_a_release_changes(self):
        # The push run at the release commit is what the tag's gate reads: that commit always changes the BOM.
        paths = {"deploy/platform/platform-bom.yaml", "deploy/platform/upstream-holds.json"}
        self.assertEqual(set(self.flow["on"]["push"]["paths"]), paths)

    def test_two_runs_of_main_never_overlap_however_they_were_started(self):
        # The daily run and one started by hand would both find no issue and both open one.
        self.assertEqual(self.flow["concurrency"], {
            "group": "bom-upstream-${{ github.ref == 'refs/heads/main' && 'main' || github.run_id }}", "cancel-in-progress": False})
        self.assertIn("github.ref == 'refs/heads/main'", self.jobs["issue"]["if"])  # no other run writes it

    def test_a_release_pull_request_runs_the_check_inside_the_required_check(self):
        test = workflow("test.yml")["jobs"]
        self.assertEqual(test["bom-upstream"]["if"], "needs.changes.outputs.bom_upstream == 'true'")
        self.assertEqual(test["changes"]["outputs"]["bom_upstream"], "${{ steps.classify.outputs.bom_upstream }}")
        self.assertIn("bom-upstream", needs_of(test["test-gate"]))
        for job in (test["bom-upstream"], self.jobs["check"]):
            self.assertEqual(job["steps"][-1]["uses"], "./.github/actions/bom-upstream")
            self.assertNotIn("continue-on-error", str(job))
        for name in ("changes", "bom-upstream"):  # the tree that would land: the default ref, not the head
            self.assertNotIn("ref", test[name]["steps"][0]["with"])
        needs = {"changes": {"result": "success", "outputs": {"reason": "r", "bom_upstream": "true"}}}
        for result, passes in (("success", True), ("failure", False), ("skipped", False), ("cancelled", False)):
            self.assertIs(ci.gate({**needs, "bom-upstream": {"result": result}})[0], passes, result)

    def compare(self, script):
        """(exit code, arguments) of the comparing step on a tree with or without its own script."""
        step = next(s for s in self.action["runs"]["steps"] if "bom_upstream.py" in s.get("run", ""))
        self.assertNotIn("if", step)
        with tempfile.TemporaryDirectory() as tmp:
            trivy = Path(tmp, "bom-upstream/trivy")
            trivy.parent.mkdir()
            trivy.write_text("#!/bin/sh\nexit 0\n")
            trivy.chmod(0o755)
            for folder in [".github/scripts"] + (["tree/.github/scripts"] if script else []):
                Path(tmp, folder).mkdir(parents=True)
                Path(tmp, folder, "bom_upstream.py").write_text("import sys\nprint(*sys.argv)\nsys.exit(1)\n")
            Path(tmp, ".github/scripts/retry.sh").symlink_to(ROOT / ".github/scripts/retry.sh")
            result = subprocess.run(["bash", "-c", step["run"]], cwd=tmp, capture_output=True, text=True,
                                    env={"PATH": "/usr/bin:/bin", "RUNNER_TEMP": tmp, "TREE": "tree", "NAME": "release/v0.17", "OUT": "line"})
            return result.returncode, result.stdout.split()

    def test_a_line_without_the_script_is_checked_with_mains_and_no_verdict_is_lost(self):
        code, args = self.compare(script=True)
        self.assertEqual((code, args[:3]), (1, ["tree/.github/scripts/bom_upstream.py", "--root", "tree"]))
        code, args = self.compare(script=False)
        self.assertEqual((code, args[:4]), (1, [".github/scripts/bom_upstream.py", "--older", "--root", "tree"]))
        self.assertIn("--trivy", args)

    def trees(self, ref, branches):
        with tempfile.TemporaryDirectory() as tmp:
            result = run_with_fakes(self.jobs["trees"]["steps"][0]["run"], {"gh": FAKE_GH}, {
                "FAKE_BRANCHES": "\n".join(branches), "GH_REPO": "o/r", "GITHUB_SHA": "a" * 40, "GITHUB_REF": ref,
                "GITHUB_REF_NAME": ref.split("/", 2)[2], "GITHUB_OUTPUT": tmp + "/out"})
            self.assertEqual(result.returncode, 0, result.stderr)
            (line,) = Path(tmp, "out").read_text().splitlines()
        self.assertTrue(line.startswith("trees="))
        return [(t["tree"], t["ref"], t["name"]) for t in json.loads(line[len("trees="):])]

    @unittest.skipUnless(shutil.which("jq"), "jq required")
    def test_main_checks_itself_and_the_newest_line_and_any_other_branch_itself_alone(self):
        head, lines = "a" * 40, ["release/v0.9", "release/v0.18", "release/v0.18-try", "release/next"]
        self.assertEqual(self.trees("refs/heads/main", lines), [("main", head, "main"), ("line", "release/v0.18", "release/v0.18")])
        self.assertEqual(self.trees("refs/heads/main", []), [("main", head, "main")])
        self.assertEqual(self.trees("refs/heads/release/v0.17", lines), [("this", head, "release/v0.17")])

    def issue(self, reports, open_issue="", check="success"):
        step = self.jobs["issue"]["steps"][-1]
        with tempfile.TemporaryDirectory() as tmp:
            for tree, files in reports.items():
                Path(tmp, "reports", tree).mkdir(parents=True)
                for name, text in files.items():
                    Path(tmp, "reports", tree, name).write_text(text)
            gh = ("import os, sys\nargs = sys.argv[1:]\nif args[:2] == ['issue', 'list']:\n    print(os.environ['OPEN'])\n"
                  "else:\n    open('calls', 'a').write(' '.join(args) + '\\n')\n")
            result = run_with_fakes("cd %s\n%s" % (tmp, step["run"]), {"gh": gh}, {
                "OPEN": open_issue, "GH_REPO": "o/r", "TITLE": step["env"]["TITLE"], "CHECK": check, "RUN_URL": "https://run.test/1",
                "TREES": '[{"tree": "main"}, {"tree": "line"}]'})
            self.assertEqual(result.returncode, 0, result.stderr)
            calls = Path(tmp, "calls")
            return calls.read_text().splitlines() if calls.exists() else [], Path(tmp, "issue.md").read_text()

    @unittest.skipUnless(shutil.which("jq"), "jq required")
    def test_one_issue_is_opened_or_kept_up_to_date_and_never_closed(self):
        step = self.jobs["issue"]["steps"][-1]
        self.assertEqual(step["env"]["TITLE"], "bom-upstream: newer versions and fixes for what the platform installs")
        self.assertNotIn("close", re.sub(r'echo "[^\n]*', "", step["run"]))
        calm = {"main": {"issue.md": "## main fine"}, "line": {"issue.md": "## line fine"}}
        self.assertEqual(self.issue(calm)[0], [])  # nothing behind: no issue is opened
        calls, body = self.issue(calm, open_issue="12")  # an open one gets the good news too, and stays open
        self.assertEqual(calls, ["api --method PATCH repos/o/r/issues/12 --field body=@issue.md --silent"])
        self.assertLess(body.index("## main fine"), body.index("## line fine"))
        behind = {**calm, "line": {"issue.md": "## line behind", "attention": "1 behind"}}
        self.assertEqual(self.issue(behind)[0], ["issue create --title %s --body-file issue.md" % step["env"]["TITLE"]])
        calls, body = self.issue({"main": calm["main"]})  # a check that died without a report is no good news
        self.assertTrue(calls[0].startswith("issue create"))
        self.assertIn("line: the check wrote no report", body)
        self.assertTrue(self.issue(calm, check="failure")[0][0].startswith("issue create"))


def run_with_fakes(script, fakes, env, *args):
    """Run a bash script with fake commands (name -> Python source) first on PATH."""
    with tempfile.TemporaryDirectory() as bindir:
        for name, source in fakes.items():
            path = Path(bindir, name)
            path.write_text("#!/usr/bin/env python3\n" + source, encoding="utf-8")
            path.chmod(0o755)
        # From the checkout's root, as a job: some steps call a script of the tree.
        return subprocess.run(["bash", "-c", script, "script", *args], capture_output=True, text=True, cwd=ROOT,
                              env={"PATH": bindir + ":/usr/bin:/bin", **env})


# GitHub's release, the identity token and the update service, as publish-update.yml asks them; logs every call.
FAKE_CURL = """import json, os, sys
args = sys.argv[1:]
url = next(arg for arg in args if arg.startswith("https://"))
header = [args[at + 1] for at, arg in enumerate(args) if arg == "-H"]
put = "PUT" in args
open(os.environ["FAKE_LOG"], "a").write(" ".join(["PUT", url] if put else [url, *header]) + "\\n")
if put:
    print("204", end="")
elif "/releases/tags/" in url:
    if not os.environ["FAKE_RELEASE"]:
        sys.exit(22)
    print(os.environ["FAKE_RELEASE"])
elif url.startswith("https://identity"):
    print(json.dumps({"value": "identity"}))
else:
    print(json.dumps({"version": os.environ["VERSION"]}))
"""

# Prints the branch names the job's `gh api` query asks for, and logs a `gh workflow run`.
FAKE_GH = """import os, sys
if sys.argv[1] == "api":
    print(os.environ["FAKE_BRANCHES"])
elif sys.argv[1:3] == ["workflow", "run"]:
    open(os.environ["FAKE_LOG"], "a").write(" ".join(sys.argv[1:]) + "\\n")
else:
    sys.exit("unexpected gh " + " ".join(sys.argv[1:]))
"""


# Lists the issues it is given, and logs every call, without the body.
FAKE_GH_ISSUE = """import os, sys
args = sys.argv[1:]
if args[:2] == ["issue", "list"]:
    print(os.environ["FAKE_ISSUES"])
if "--body" in args:
    args = args[:args.index("--body")]
open(os.environ["FAKE_LOG"], "a").write(" ".join(args) + "\\n")
"""


class ReleaseLineScanTests(unittest.TestCase):
    """The daily scan of main starts the full scan of the newest release line (GitHub schedules main only)."""

    def setUp(self):
        self.flow = workflow("security-scan.yml")
        self.job = self.flow["jobs"]["scan-release-line"]

    def test_it_runs_after_the_scan_of_main_with_a_token_that_starts_runs_and_no_checkout(self):
        self.assertEqual(needs_of(self.job), ["security-gate"])
        self.assertEqual(self.job["permissions"], {"contents": "read", "actions": "write"})
        self.assertNotIn("continue-on-error", self.job)
        (step,) = self.job["steps"]
        self.assertNotIn("uses", step)
        self.assertNotIn("${{", step["run"], "event values go through env, never into the script")
        self.assertEqual(step["env"], {"GH_TOKEN": "${{ github.token }}", "GH_REPO": "${{ github.repository }}"})
        # The started run is a manual run of the line: it scans everything there, and a failure opens the issue
        # that names the line (full-scan-issue, MergeQueueTests and test_the_issues_of_a_red_run_name_their_branch).
        self.assertIn("workflow_dispatch", self.flow["on"])

    def start(self, branches):
        with tempfile.TemporaryDirectory() as tmp:
            log, summary = Path(tmp, "log"), Path(tmp, "summary")
            log.write_text("")
            result = run_with_fakes(self.job["steps"][0]["run"], {"gh": FAKE_GH},
                                    {"FAKE_BRANCHES": "\n".join(branches), "FAKE_LOG": str(log),
                                     "GH_REPO": "o/r", "GITHUB_STEP_SUMMARY": str(summary)})
            self.assertEqual(result.returncode, 0, result.stderr)
            return log.read_text().splitlines()

    def test_it_starts_the_scan_of_the_newest_line_by_version(self):
        self.assertEqual(self.start(["release/v0.9", "release/v0.14", "release/v0.15", "release/v0.15-try",
                                     "release/next"]),
                         ["workflow run security-scan.yml --ref release/v0.15"])
        self.assertEqual(self.start(["release/v0.15", "release/v1.0"]),
                         ["workflow run security-scan.yml --ref release/v1.0"])

    def test_without_a_line_it_starts_nothing(self):
        self.assertEqual(self.start([]), [])
        self.assertEqual(self.start(["release/next"]), [])


# helm: `show chart` of a .tgz or of a published version, `pull --untar`, `push` (logged). The registry is a folder
# of .tgz files named <name>-<version>.tgz; FAKE_ANSWER, when set, is the answer of every read of the registry.
# Helm's answer for a version that is not published, measured with Helm 3.21.4 and 4.3.2 (CI) against GHCR.
ABSENT = 'Error: failed to perform "FetchReference" on source: %s:%s: not found'
FAKE_HELM = """import os, sys, tarfile
args, registry = sys.argv[1:], os.environ["FAKE_REGISTRY"]
def published(ref):
    return os.path.join(registry, ref.rsplit("/", 1)[1] + "-" + args[args.index("--version") + 1] + ".tgz")
if args[:2] == ["show", "chart"]:
    path = args[2] if args[2].endswith(".tgz") else published(args[2])
    if not args[2].endswith(".tgz") and os.environ.get("FAKE_ANSWER"):
        sys.exit("Pulling ...\\n" + os.environ["FAKE_ANSWER"])
    if not os.path.exists(path):
        sys.exit(""" + repr(ABSENT) + """ % (args[2].removeprefix("oci://"), args[args.index("--version") + 1]))
    with tarfile.open(path) as tgz:
        print(next(tgz.extractfile(m).read().decode() for m in tgz if m.name.endswith("/Chart.yaml")), end="")
elif args[0] == "pull":
    with tarfile.open(published(args[1])) as tgz:
        tgz.extractall(args[args.index("--untardir") + 1])
    print("Pulled: " + args[1].removeprefix("oci://") + os.environ["FAKE_DIGEST"] % ("1" * 64), file=sys.stderr)
elif args[0] == "push":
    failures = os.path.join(registry, "failures")
    if os.path.exists(failures) and (left := open(failures).read().splitlines()):
        open(failures, "w").write("\\n".join(left[1:]))
        sys.exit(left[0])
    open(os.path.join(registry, "pushed"), "a").write(" ".join(args[1:]) + "\\n")
    print("Pushed: ..." + os.environ["FAKE_DIGEST"] % ("2" * 64))
else:
    sys.exit("unexpected helm " + " ".join(args))
"""


class BuildpacksMirrorTests(unittest.TestCase):
    pod = yaml.safe_load((ROOT / "test/function-builds/buildpacks-pod.yaml").read_text())["spec"]

    def test_fetch_creates_run_mount_before_creator_exports(self):
        fetch = self.pod["initContainers"][0]
        self.assertIn({"name": "out", "mountPath": "/out"}, fetch["volumeMounts"])
        with tempfile.TemporaryDirectory() as tmp:
            for mount in fetch["volumeMounts"]:
                Path(tmp, mount["mountPath"].lstrip("/")).mkdir()
            with tarfile.open(Path(tmp, "archive/source.tar"), "w"):
                pass
            code = fetch["args"][0].replace("'/", "'")
            subprocess.run([*fetch["command"], code], cwd=tmp, check=True)
            self.assertTrue(Path(tmp, "out/layout.invalid/run").is_dir())

    def test_fixture_output_is_moved_before_write_access_is_removed(self):
        prepare = self.pod["initContainers"][-1]
        code = prepare["args"][0].replace("'/out/", "'out/")
        with tempfile.TemporaryDirectory() as tmp:
            image = Path(tmp, "out/layout.invalid/app/result")
            image.mkdir(parents=True)
            index = image / "index.json"
            index.write_text('{"manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json"}]}')
            alias = image / "alias"
            alias.hardlink_to(index)
            self.assertNotEqual(subprocess.run([*prepare["command"], code], cwd=tmp, capture_output=True).returncode, 0)
            alias.unlink()
            subprocess.run([*prepare["command"], code], cwd=tmp, check=True)
            self.assertEqual(Path(tmp, "out/image/index.json").stat().st_mode & 0o777, 0o444)

    @unittest.skipUnless(shutil.which("jq"), "jq required")
    def test_only_copy_qualified_manifests_and_print_anonymously_read_pins(self):
        script = (ROOT / ".github/scripts/mirror_function_buildpacks.sh").read_text()
        crane = re.search(r'craneImage\s+= "([^"]+)"', (ROOT / "internal/cloud/sandbox/build.go").read_text()).group(1)
        pins = dict(re.findall(r"\[(builder|run)\]=(\d+\.\d+\.\d+@sha256:[a-f0-9]{64})", script))
        self.assertEqual(set(pins), {"builder", "run"})
        fetch, pull, creator, prepare = self.pod["initContainers"]
        push, = self.pod["containers"]
        self.assertEqual([c["name"] for c in (fetch, pull, creator, prepare, push)],
                         ["fetch", "run-image", "creator", "prepare-output", "push"])
        self.assertEqual((pull["image"], push["image"]), (crane, crane))
        for kind, ref in (("builder", creator["image"]), ("run", pull["args"][-2])):
            self.assertEqual(ref, f"docker.io/paketobuildpacks/{kind}-jammy-full@{pins[kind].split('@')[1]}")
        docker = '''import os, sys
from pathlib import Path
args = sys.argv[sys.argv.index(os.environ["CRANE"]) + 1:]
assert ("--mount" in sys.argv) == (os.environ["MODE"] == "copy")
kind = "builder" if "builder" in args[-1] else "run"
tag, digest = os.environ[kind].split("@")
src = "docker.io/paketobuildpacks/" + kind + "-jammy-full"
dst = "ghcr.io/mutex-solutions/proxcloud-buildpacks-" + kind
served = Path(os.environ["DOCKER_CONFIG"], kind)
if args[0] == "copy":
    assert "--no-clobber" in args and args[-2:] == [src + "@" + digest, dst + ":" + tag]
    with served.open("x") as f:
        f.write("wrong" if os.environ["FAIL"] == "readback" else digest)
elif args[0] == "digest" and args[-1] == src + ":" + tag:
    assert "--platform=linux/amd64" in args
    print("wrong" if os.environ["FAIL"] == "upstream" and kind == "run" else digest)
elif args == ["digest", dst + ":" + tag]:
    print(served.read_text())
else:
    assert args[0] == "config" and args[-1] in [src + "@" + digest, dst + "@" + digest]
    print('{"os":"linux","architecture":"amd64"}' if os.environ["FAIL"] != "arch" else '{}')
'''
        with tempfile.TemporaryDirectory() as tmp:
            def invoke(mode, fail=""):
                return run_with_fakes(script, {"docker": docker}, {"CRANE": crane, "MODE": mode, "DOCKER_CONFIG": tmp,
                                                                 "FAIL": fail, **pins}, mode)

            self.assertNotEqual(invoke("copy", "upstream").returncode, 0)
            self.assertEqual(list(Path(tmp).iterdir()), [])  # both checked before the first copy
            self.assertNotEqual(invoke("copy", "readback").returncode, 0)
            self.assertNotEqual(invoke("copy").returncode, 0)  # never overwrite a different manifest
            Path(tmp, "builder").unlink()
            for _ in range(2):
                result = invoke("copy")
                self.assertEqual((result.returncode, result.stdout), (0, ""), result.stderr)
            self.assertNotEqual(invoke("verify", "arch").returncode, 0)
            result = invoke("verify")
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(yaml.safe_load(result.stdout), {"buildpacks" + k.title(): f"ghcr.io/mutex-solutions/proxcloud-buildpacks-{k}:{v}"
                                                             for k, v in pins.items()})


class ChartPublishTests(unittest.TestCase):
    """A chart version that exists is never replaced: the same content is skipped, other content fails."""

    # One tag flow each; `attest-chart` signs what `publish` pushed and pushes nothing.
    JOBS = ("publish", "publish-k8s-chart", "publish-db-chart", "publish-platform-chart", "publish-sandbox-chart",
            "publish-gateway-chart", "publish-registry-chart", "publish-vault-chart", "publish-ironic-chart")

    def test_chart_tests_use_only_locked_wheels(self):
        run = step_of("helm.yml", "lint", "Test the portal and services gateway charts")
        self.assertIn("pip install -q --only-binary=:all: --require-hashes -r deploy/charts/requirements.txt", run)

    def test_every_publish_job_pushes_through_the_script_only(self):
        jobs = workflow("helm.yml")["jobs"]
        self.assertEqual({name for name in jobs if name.startswith("publish")}, set(self.JOBS))
        for name in self.JOBS:
            with self.subTest(job=name):
                runs = [step["run"] for step in jobs[name]["steps"] if "run" in step]
                last = runs[-1].strip().splitlines()[-1]
                self.assertRegex(last, r'^bash \.github/scripts/publish_chart\.sh "\$OCI_REPO" "/tmp/pkg/\$\w+-\$version\.tgz"$')
                for run in runs:
                    self.assertNotIn("helm push", run)
                    self.assertNotIn("exit 0", run)  # the old skip of any published version, whatever its content

    def test_opt_in_charts_require_their_own_exact_tag_before_packaging(self):
        flow = workflow("helm.yml")
        for service, other in (("vault", "ironic"), ("ironic", "vault")):
            chart = "proxcloud-" + service
            job = flow["jobs"][f"publish-{service}-chart"]
            env = job["env"]
            self.assertEqual((env["CHART_DIR"], env["CHART_NAME"]), ("deploy/charts/" + chart, chart))
            self.assertIn(chart + "-v*", flow["on"]["push"]["tags"])
            self.assertEqual(job["if"], f"github.event_name == 'push' && startsWith(github.ref_name, '{chart}-v')")
            self.assertEqual(job["permissions"], {"contents": "read", "packages": "write"})
            steps = job["steps"]
            check = next(i for i, s in enumerate(steps) if "helm show chart" in s.get("run", ""))
            login = next(i for i, s in enumerate(steps) if "helm registry login" in s.get("run", ""))
            self.assertLess(check, login)
            self.assertLess(login, len(steps) - 1)
            version = yaml.safe_load((ROOT / env["CHART_DIR"] / "Chart.yaml").read_text())["version"]
            # Exercise the actual tag check and package commands, never login or touch OCI.
            with tempfile.TemporaryDirectory() as tmp:
                Path(tmp, ".github/scripts").mkdir(parents=True)
                Path(tmp, ".github/scripts/publish_chart.sh").write_text('printf "publisher: %s %s\\n" "$1" "$2"\n')
                fake_helm = '''import os, sys
chart = os.environ["CHART_DIR"]
if sys.argv[1:] == ["show", "chart", chart]:
    print("version:", os.environ["SOURCE_VERSION"])
elif sys.argv[1:] == ["package", chart, "-d", "/tmp/pkg"]:
    print("packaged")
else:
    sys.exit("unexpected Helm invocation")
'''
                script = f'cd "{tmp}"\n' + steps[check]["run"] + "\n" + steps[-1]["run"]
                for tag, allowed in ((f"{chart}-v{version}", True), (f"{chart}-v{version}-wrong", False),
                                     (f"proxcloud-{other}-v{version}", False), (f"v{version}", False)):
                    with self.subTest(chart=chart, tag=tag):
                        result = run_with_fakes(script, {"helm": fake_helm}, {
                            **env, "OCI_REPO": "oci://registry.invalid/charts", "GITHUB_REF_NAME": tag, "SOURCE_VERSION": version})
                        self.assertEqual(result.returncode == 0, allowed, result.stderr)
                        expected = ["packaged", f"publisher: oci://registry.invalid/charts /tmp/pkg/{chart}-{version}.tgz"]
                        self.assertEqual(result.stdout.splitlines(), expected if allowed else [])

    def test_the_sandbox_chart_is_not_published_without_the_digest_of_its_images(self):
        steps = workflow("helm.yml")["jobs"]["publish-sandbox-chart"]["steps"]
        for pin, code in {"pending": 1, "sha256:" + "0a" * 32: 0}.items():
            with self.subTest(pin=pin), tempfile.TemporaryDirectory() as tmp:
                Path(tmp, "chart").mkdir()
                Path(tmp, "chart/values.yaml").write_text(f"images:\n  proxy: ghcr.io/o/p:dev-0a1b2c3@{pin}\n", encoding="utf-8")
                Path(tmp, ".github/scripts").mkdir(parents=True)
                Path(tmp, ".github/scripts/publish_chart.sh").write_text("echo published\n", encoding="utf-8")
                result = run_with_fakes(f"cd '{tmp}'\n" + steps[-1]["run"], {"helm": "print('version: 0.2.7')\n"}, {
                    "GITHUB_REF_NAME": "proxcloud-sandbox-v0.2.7", "SANDBOX_CHART_NAME": "proxcloud-sandbox",
                    "SANDBOX_CHART_DIR": "chart", "OCI_REPO": "oci://ghcr.io/o/charts"})
                self.assertEqual((result.returncode, "published" in result.stdout), (code, not code), result.stderr)

    @staticmethod
    def package(folder, name, template):
        chart = Path(folder, "src", name)
        (chart / "templates").mkdir(parents=True, exist_ok=True)
        (chart / "Chart.yaml").write_text(f"apiVersion: v2\nname: {name}\nversion: 1.2.3\n", encoding="utf-8")
        (chart / "templates" / "a.yaml").write_text(template, encoding="utf-8")
        path = Path(folder, f"{name}-1.2.3.tgz")
        with tarfile.open(path, "w:gz") as tgz:
            tgz.add(chart, arcname=name)
        return path

    def publish(self, published_template, answer="", failures=(), digest="\nDigest: sha256:%s"):
        with tempfile.TemporaryDirectory() as tmp:
            registry = Path(tmp, "registry")
            registry.mkdir()
            Path(registry, "failures").write_text("\n".join(failures), encoding="utf-8")
            if published_template is not None:
                self.package(registry, "demo", published_template)
            built = self.package(Path(tmp, "built"), "demo", "kind: A\n")
            output = Path(tmp, "output")
            result = run_with_fakes((ROOT / ".github/scripts/publish_chart.sh").read_text(encoding="utf-8"),
                                    {"helm": FAKE_HELM, "sleep": "import sys; print('slept', sys.argv[1])\n"},
                                    {"FAKE_REGISTRY": str(registry), "FAKE_ANSWER": answer, "GITHUB_OUTPUT": str(output),
                                     "FAKE_DIGEST": digest}, "oci://ghcr.io/o/charts", str(built))
            self.handed_on = output.read_text() if output.exists() else ""
            pushed = Path(registry, "pushed")
            return result, (pushed.read_text().split() if pushed.exists() else [])

    def test_a_new_version_is_pushed(self):
        result, pushed = self.publish(None)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(pushed[1:], ["oci://ghcr.io/o/charts"])
        self.assertEqual(self.handed_on, "digest=sha256:" + "2" * 64 + "\n")  # of the push, for `attest-chart`
        # GHCR answers "denied" for a package that does not exist yet: the first version of a new chart.
        result, pushed = self.publish(None, "Error: ... response status code 403: denied: requested access to the "
                                            "resource is denied")
        self.assertEqual((result.returncode, pushed[1:]), (0, ["oci://ghcr.io/o/charts"]), result.stderr)

    def test_a_push_ghcr_does_not_tag_yet_is_tried_again(self):
        lag = 'Error: failed to perform "Tag" on destination: sha256:' + "0a" * 32 + ": not found"
        result, pushed = self.publish(None, failures=[lag, lag])
        self.assertEqual((result.returncode, pushed[1:]), (0, ["oci://ghcr.io/o/charts"]), result.stderr)
        self.assertEqual(re.findall(r"slept (\d+)", result.stdout), ["10", "20"])
        result, pushed = self.publish(None, failures=[lag] * 5)  # and not for ever
        self.assertEqual((result.returncode, pushed), (1, []))
        self.assertEqual(re.findall(r"slept (\d+)", result.stdout), ["10", "20", "40", "80"])
        for other in ("Error: ... response status code 403: denied", lag.replace("Tag", "Push")):
            with self.subTest(failure=other):
                result, pushed = self.publish(None, failures=[other])
                self.assertEqual((result.returncode, pushed), (1, []))
                self.assertNotIn("slept", result.stdout)

    def test_a_read_that_cannot_tell_pushes_nothing(self):
        # A push over a published version replaces it; so does a push after a read that failed for another reason.
        for answer in ("Error: ... response status code 502: Bad Gateway",
                       "Error: failed to perform \"FetchReference\" on source: ghcr.io/o/charts/demo:1.2.4: not found",
                       "Error: ... dial tcp: i/o timeout"):
            with self.subTest(answer=answer):
                result, pushed = self.publish(None, answer)
                self.assertEqual(result.returncode, 1)
                self.assertIn("::error::cannot tell whether chart demo 1.2.3 is published", result.stderr)
                self.assertEqual(pushed, [])

    def test_the_same_content_is_skipped(self):
        # A new archive of the same files: helm package writes the time into it, so only the files are compared.
        result, pushed = self.publish("kind: A\n")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("already published with the same content", result.stdout)
        self.assertEqual(pushed, [])
        # A job that runs again after a push hands on the digest that is served, so the chart still gets its attestation.
        self.assertEqual(self.handed_on, "digest=sha256:" + "1" * 64 + "\n")

    def test_a_digest_that_helm_does_not_name_fails_the_job_that_can_run_again(self):
        # Handing on nothing would leave this job green, and `attest-chart` red however often it runs.
        for digest in ("%.0s", "\nDigest: sha256:%.9s", "\nDigest: sha256:%s\nDigest: sha256:" + "3" * 64):
            for published in (None, "kind: A\n"):
                with self.subTest(digest=digest, published=published):
                    result, _ = self.publish(published, digest=digest)
                    self.assertEqual((result.returncode, self.handed_on), (1, ""), result.stdout)
                    self.assertIn("is published, but Helm did not name one digest: run the failed job again", result.stderr)

    def test_other_content_fails_and_pushes_nothing(self):
        result, pushed = self.publish("kind: B\n")
        self.assertEqual(result.returncode, 1)
        self.assertIn("::error::chart demo 1.2.3 is already published with other content", result.stderr)
        self.assertIn("< kind: B", result.stdout)  # the diff, published first
        self.assertEqual((pushed, self.handed_on), ([], ""))


def step_of(name, job, step):
    """The script of one named step."""
    return next(s for s in workflow(name)["jobs"][job]["steps"] if s.get("name") == step)["run"]


# docker: the pushes are logged and answered as Docker 28 and 29 answer them.
FAKE_DOCKER = """import os, sys
args = sys.argv[1:]
open(os.environ["FAKE_LOG"], "a").write(" ".join(args[:3]) + "\\n")
if args[0] == "push":
    print("The push refers to repository [x]\\n0a1b2c3d4e5f: Pushed\\n" + args[1].rsplit(":", 1)[1] + ": digest: sha256:" + "a" * 64 + " size: 1813")
"""


class ReleaseImageTests(unittest.TestCase):
    """An image of a release goes up under a tag of its run, is attested, and only then gets the release's tag
    (release_images.py, test_release_images.py)."""

    def test_the_release_waits_for_the_tags_the_tags_for_the_attestation_and_that_for_every_image(self):
        jobs = workflow("docker.yml")["jobs"]
        self.assertEqual([needs_of(jobs[job]) for job in ("attest", "tag-images", "release")],
                         [["changes", "build"], ["changes", "attest"], ["changes", "tag-images"]])
        attest, tag = jobs["attest"], jobs["tag-images"]
        # The right to sign is in a job without a checkout and without a registry login, and in no other job.
        self.assertEqual(attest["permissions"], {"id-token": "write", "attestations": "write"})
        self.assertNotIn("checkout", str(attest["steps"]))
        self.assertNotIn("login", str(attest["steps"]))
        self.assertEqual([job for job, body in jobs.items() if "id-token" in body.get("permissions", {})], ["attest"])
        self.assertEqual(attest["steps"][-1]["with"], {"subject-checksums": "SHA256SUMS"})
        # Every image of the build, written out: `changes` may run on our own runners, so a job that signs reads no list of it.
        self.assertEqual(attest["steps"][1]["env"]["IMAGES"].split(),
                         [leg["image"] for leg in jobs["build"]["strategy"]["matrix"]["include"]])
        self.assertEqual(tag["permissions"], {"contents": "read", "packages": "write", "attestations": "read"})
        # What was attested is what is tagged, and what is tagged is what the Release names.
        self.assertEqual(tag["steps"][-1]["env"]["DIGESTS"], "${{ needs.attest.outputs.digests }}")
        self.assertEqual(tag["steps"][-1]["run"], "python3 .github/scripts/release_images.py tag")
        notes = [step for step in jobs["release"]["steps"] if "release_images.py" in step.get("run", "")]
        self.assertEqual([(step["env"], step["run"]) for step in notes], [
            ({"DIGESTS": "${{ needs.tag-images.outputs.digests }}"},
             "python3 .github/scripts/release_images.py notes >> /tmp/notes.md")])
        names = [step.get("name") for step in jobs["release"]["steps"]]
        self.assertLess(names.index("Assemble release notes"), jobs["release"]["steps"].index(notes[0]))
        self.assertLess(jobs["release"]["steps"].index(notes[0]), names.index("Create GitHub Release"))
        # The digest is handed on by the leg that pushed it, after the push, under one name for every attempt.
        build = jobs["build"]["steps"]
        self.assertEqual(build[-2]["name"], "Push the scanned image")
        self.assertEqual((build[-1]["if"], build[-1]["with"]["name"], build[-1]["with"]["path"]),
                         ("github.ref_type == 'tag'", "image-digest-${{ matrix.image }}", "digest/"))
        self.assertEqual(attest["steps"][0]["with"], {"pattern": "image-digest-*", "path": "digests", "merge-multiple": True})

    def push(self, tmp, **env):
        log = Path(tmp, "log")
        log.write_text("")
        result = run_with_fakes(f"cd '{tmp}'\n" + step_of("docker.yml", "build", "Push the scanned image"),
                                {"docker": FAKE_DOCKER}, {"FAKE_LOG": str(log), "IMAGE_REF": "ghcr.io/o/proxcloud-api",
                                                          "GITHUB_RUN_ID": "4711", "GITHUB_RUN_ATTEMPT": "1", **env})
        self.assertEqual(result.returncode, 0, result.stderr)
        return [line for line in log.read_text().splitlines() if line.startswith("push")]

    def test_a_leg_of_a_release_never_pushes_the_releases_tag_and_can_run_again(self):
        release = {"GITHUB_REF_TYPE": "tag", "LOCAL_IMAGE": "ghcr.io/o/proxcloud-api:v0.18.0"}
        with tempfile.TemporaryDirectory() as tmp:
            self.assertEqual(self.push(tmp, **release), ["push ghcr.io/o/proxcloud-api:build-4711-1"])
            self.assertEqual(self.push(tmp, **{**release, "GITHUB_RUN_ATTEMPT": "2"}),
                             ["push ghcr.io/o/proxcloud-api:build-4711-2"])
            self.assertEqual(Path(tmp, "digest/proxcloud-api.txt").read_text(), "a" * 64 + "  ghcr.io/o/proxcloud-api\n")
        with tempfile.TemporaryDirectory() as tmp:
            branch = {"GITHUB_REF_TYPE": "branch", "LOCAL_IMAGE": "ghcr.io/o/proxcloud-api:dev-0a1b2c3"}
            self.assertEqual(self.push(tmp, **branch), ["push ghcr.io/o/proxcloud-api:dev-0a1b2c3"])
            self.assertFalse(Path(tmp, "digest").exists())

    def test_the_attested_list_is_every_image_of_the_build_once(self):
        images = "proxcloud-web proxcloud-api"
        api, web = ("%s  ghcr.io/o/proxcloud-%s\n" % (hex_ * 64, name) for hex_, name in (("a", "api"), ("b", "web")))
        for files, ok in (((web, api), True), ((api,), False), ((api, web, "c" * 64 + "  ghcr.io/o/other\n"), False),
                          ((api, web, api), False), ((api, web.replace("b", "x", 1)), False), ((api, web + "END\n"), False)):
            with self.subTest(files=files), tempfile.TemporaryDirectory() as tmp:
                Path(tmp, "digests").mkdir()
                for number, text in enumerate(files):
                    Path(tmp, "digests", f"{number}.txt").write_text(text)
                script = step_of("docker.yml", "attest", "Require one digest of every image of the build, and nothing else")
                result = run_with_fakes(f"cd '{tmp}'\n" + script, {}, {
                    "IMAGES": images, "GITHUB_REPOSITORY_OWNER": "o", "GITHUB_OUTPUT": str(Path(tmp, "out"))})
                self.assertEqual(result.returncode == 0, ok, result.stdout + result.stderr)
                self.assertEqual(Path(tmp, "out").exists(), ok)
                if ok:
                    self.assertEqual(Path(tmp, "out").read_text(), f"digests<<END\n{api}{web}END\n")

    def test_a_manual_tag_never_reads_like_a_commit(self):
        # dev-<commit> is the image that the push of that commit published.
        script = step_of("docker.yml", "build", "Compute tag")
        for suffix, tag in (("", "dev-0a1b2c3"), ("test-metrics", "dev-test-metrics"), ("abc123", "dev-abc123"),
                            ("test-0a1b2c3", "dev-test-0a1b2c3"), ("ABC123", "dev-ABC123"), ("0a1b2c3", None),
                            ("20261225", None), ("ABCD123", None), ("aBcd123", None), ("F" * 40, None), ("f" * 41, "dev-" + "f" * 41),
                            ("0a1b2c3d" * 5, None), ("a b", None),
                            # More than one line: each one is a good suffix, together they would write an output of their own.
                            ("ok\ntag=v9.9.9", None), ("ok\nother", None), ("ok\n", None), ("ok\r\nother", None), ("ok\n::notice::x", None)):
            with self.subTest(suffix=suffix), tempfile.TemporaryDirectory() as tmp:
                output = Path(tmp, "out")
                result = run_with_fakes(script, {}, {"MANUAL_TAG": suffix, "GITHUB_REF_TYPE": "branch",
                                                     "GITHUB_SHA": "0a1b2c3d" * 5, "GITHUB_OUTPUT": str(output)})
                self.assertEqual(result.returncode, 0 if tag else 1, result.stdout)
                self.assertEqual(output.read_text() if output.exists() else None, f"tag={tag}\n" if tag else None)
                self.assertEqual(result.stdout.count("\n"), 0 if tag else 1, result.stdout)


# helm for the step that fetches the bundled charts: FAKE_CHARTS holds the archives "upstream" serves.
FAKE_DEPENDENCY_HELM = """import os, shutil, sys
if sys.argv[1:3] == ["dependency", "build"]:
    shutil.copytree(os.environ["FAKE_CHARTS"], os.path.join(sys.argv[3], "charts"))
"""


class ChartInputTests(unittest.TestCase):
    """What goes into a published chart: a merged commit, one known Helm release, and the archives that were reviewed."""

    def test_every_publish_job_checks_the_commit_the_helm_binary_and_the_archives_before_the_login(self):
        flow = workflow("helm.yml")
        for name in ChartPublishTests.JOBS:
            with self.subTest(job=name):
                steps = flow["jobs"][name]["steps"]
                runs = [step.get("run", "") for step in steps]
                login = next(i for i, run in enumerate(runs) if "helm registry login" in run)
                install = runs.index("bash .github/scripts/install_helm.sh")
                commit = runs.index("python3 .github/scripts/release_policy.py " + ("line" if name == "publish" else "chart"))
                self.assertLess(commit, install)
                self.assertLess(install, login)
                self.assertEqual(steps[0]["with"]["fetch-depth"], 0)
                self.assertFalse([step for step in (steps[commit], steps[install]) if "if" in step or "continue-on-error" in step])
        self.assertNotIn("setup-helm", str(flow))
        fetch = "Fetch the bundled charts and compare them with the reviewed list"
        names = [step.get("name") for step in flow["jobs"]["publish"]["steps"]]
        self.assertLess(names.index("Install the pinned Helm release"), names.index(fetch))
        self.assertLess(names.index(fetch), names.index("ghcr login"))
        self.assertEqual(step_of("helm.yml", "publish", fetch), step_of("helm.yml", "lint", fetch))
        for job in flow["jobs"].values():
            self.assertLessEqual(str(job).count("helm dependency build"), 1)  # nothing fetches them again unchecked

    def test_the_app_chart_is_attested_by_a_job_that_runs_nothing_of_the_repository(self):
        jobs = workflow("helm.yml")["jobs"]
        attest = jobs["attest-chart"]
        self.assertEqual(attest["permissions"], {"id-token": "write", "attestations": "write"})
        self.assertNotIn("checkout", str(attest))
        self.assertEqual((attest["needs"], attest["if"]), ("publish", jobs["publish"]["if"]))
        self.assertEqual(attest["env"]["DIGEST"], "${{ needs.publish.outputs.digest }}")
        self.assertEqual(jobs["publish"]["outputs"], {"digest": "${{ steps.publish.outputs.digest }}"})
        self.assertEqual(jobs["publish"]["steps"][-1]["id"], "publish")
        self.assertEqual([job for job, body in jobs.items() if "id-token" in body.get("permissions", {})], ["attest-chart"])
        verify = attest["steps"][-1]["run"]
        for flag in ('/.github/workflows/helm.yml@$GITHUB_REF"', '--cert-identity "$identity"', '--source-ref "$GITHUB_REF"'):
            self.assertIn(flag, verify)

    def test_the_reviewed_list_names_the_locked_charts(self):
        chart = ROOT / "deploy/charts/proxcloud"
        lines = (chart / "charts.sha256").read_text(encoding="utf-8").splitlines()
        lock = yaml.safe_load((chart / "Chart.lock").read_text(encoding="utf-8"))["dependencies"]
        for line in lines:
            self.assertRegex(line, r"^[0-9a-f]{64}  [a-z0-9.-]+\.tgz$")
        self.assertEqual([line.split()[1] for line in lines], sorted("%(name)s-%(version)s.tgz" % entry for entry in lock),
                         "a new version of a bundled chart needs its sha256 (docs/ci-release.md)")
        self.assertIn("charts.sha256", (chart / ".helmignore").read_text(encoding="utf-8").splitlines())  # not in the package

    def test_an_archive_that_is_not_the_reviewed_one_stops_the_job(self):
        script = step_of("helm.yml", "publish", "Fetch the bundled charts and compare them with the reviewed list")
        for change, ok in ((None, True), ("other content", False), ("one more", False), ("one missing", False)):
            with self.subTest(change=change), tempfile.TemporaryDirectory() as tmp:
                served, chart = Path(tmp, "served"), Path(tmp, "chart")
                served.mkdir()
                chart.mkdir()
                for name in ("a-1.tgz", "b-2.tgz"):
                    Path(served, name).write_text(name)
                listed = subprocess.run("sha256sum *.tgz", shell=True, cwd=served, capture_output=True, text=True, check=True)
                Path(chart, "charts.sha256").write_text(listed.stdout)
                if change == "other content":
                    Path(served, "b-2.tgz").write_text("x")
                elif change == "one more":
                    Path(served, "c-3.tgz").write_text("x")
                elif change:
                    Path(served, "b-2.tgz").unlink()
                result = run_with_fakes(script, {"helm": FAKE_DEPENDENCY_HELM}, {"CHART_DIR": str(chart), "FAKE_CHARTS": str(served)})
                self.assertEqual(result.returncode == 0, ok, result.stdout + result.stderr)

    def test_a_helm_archive_that_is_not_the_named_one_is_never_unpacked(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "linux-amd64").mkdir()
            Path(tmp, "linux-amd64/helm").write_text("helm")
            archive = Path(tmp, "served.tar.gz")
            with tarfile.open(archive, "w:gz") as tgz:
                tgz.add(Path(tmp, "linux-amd64/helm"), arcname="linux-amd64/helm")
            digest = subprocess.run(["sha256sum", str(archive)], capture_output=True, text=True, check=True).stdout.split()[0]
            size = str(archive.stat().st_size)
            curl = "import shutil, sys; shutil.copy(%r, sys.argv[sys.argv.index('--output') + 1])" % str(archive)
            for number, (sha, length, ok) in enumerate(((digest, size, True), ("0" * 64, size, False), (digest, "1", False))):
                with self.subTest(sha=sha, size=length):
                    temp, path = Path(tmp, f"runner{number}"), Path(tmp, f"path{number}")
                    result = run_with_fakes((ROOT / ".github/scripts/install_helm.sh").read_text(encoding="utf-8"), {"curl": curl}, {
                        "HELM_VERSION": "9.9.9", "HELM_SHA256": sha, "HELM_SIZE": length, "RUNNER_TEMP": str(temp),
                        "GITHUB_PATH": str(path)})
                    self.assertEqual(result.returncode == 0, ok, result.stderr)
                    self.assertEqual((Path(temp, "helm/helm").exists(), path.exists()), (ok, ok))


class SandboxTemplatePinTests(unittest.TestCase):
    """The build of the sandbox images cannot write to the repository; the job that can takes names and digests only."""
    LINE = "base ghcr.io/mutex-solutions/sandbox-base:20261225-0a1b2c3@sha256:" + "a" * 64 + "\n"

    def test_the_rights_are_apart(self):
        jobs = workflow("sandbox-templates.yml")["jobs"]
        self.assertEqual(jobs["build"]["permissions"], {"contents": "read", "packages": "write"})
        self.assertEqual(jobs["build"]["steps"][0]["with"], {"persist-credentials": False})
        self.assertEqual(jobs["pin"]["permissions"], {"contents": "write", "pull-requests": "write"})
        self.assertEqual(jobs["pin"]["needs"], "build")
        for item in ("build.sh", "docker", "secrets.", "packages"):
            self.assertNotIn(item, str(jobs["pin"]).replace("secrets.GITHUB_TOKEN", ""))

    def pin(self, repo, digests, open_request="", run="1"):
        Path(repo, "digests").mkdir(exist_ok=True)
        Path(repo, "digests/digests.txt").write_text(digests)
        log = Path(repo, "../log")
        log.write_text("")
        gh = ("import os, sys\nopen(os.environ['FAKE_LOG'], 'a').write(' '.join(sys.argv[1:3]) + '\\n')\n"
              "if sys.argv[1:3] == ['pr', 'list']: print(os.environ['FAKE_OPEN'])\n")
        sha = subprocess.run(["git", "rev-parse", "HEAD"], cwd=repo, capture_output=True, text=True, check=True).stdout.strip()
        result = run_with_fakes(f"cd '{repo}'\n" + step_of("sandbox-templates.yml", "pin", "Pin the new digests"), {"gh": gh}, {
            "GITHUB_SHA": sha, "GITHUB_RUN_ID": run, "FAKE_LOG": str(log), "FAKE_OPEN": open_request, "HOME": str(repo)})
        return result, log.read_text().splitlines()

    def test_the_job_pins_can_run_again_and_takes_nothing_but_names_and_digests(self):
        with tempfile.TemporaryDirectory() as tmp:
            def git(*args):
                return subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@example.invalid", *args], cwd=tmp,
                                      check=True, capture_output=True, text=True).stdout
            git("init", "--quiet", "--bare", "origin")
            git("init", "--quiet", "-b", "main", "source")
            Path(tmp, "source/deploy/templates").mkdir(parents=True)
            Path(tmp, "source/deploy/templates/images.yaml").write_text("images:\n  base: old\n  node: kept\n")
            git("-C", "source", "add", ".")
            git("-C", "source", "commit", "--quiet", "-m", "x")
            node = self.LINE.replace("base", "node")
            newer, pinned = self.LINE.replace("a" * 64, "b" * 64), {}
            for attempt, (run, digests, open_request, calls) in enumerate((
                    ("1", self.LINE, "", ["pr list", "pr create"]),
                    ("2", node, "", ["pr list", "pr create"]),  # another run of the same commit, with other templates
                    ("1", self.LINE, "7", ["pr list"]),  # the job again: a new checkout, nothing to push
                    ("1", self.LINE, "", ["pr list", "pr create"]),  # again, after a stop between the push and the request
                    ("1", newer, "7", ["pr list"]))):  # every job again: new digests
                with self.subTest(attempt=attempt):
                    git("clone", "--quiet", "source", f"run{attempt}")
                    git("-C", f"run{attempt}", "remote", "set-url", "origin", str(Path(tmp, "origin")))
                    result, log = self.pin(Path(tmp, f"run{attempt}"), digests, open_request, run)
                    self.assertEqual((result.returncode, log), (0, calls), result.stderr)
                    before = dict(pinned)
                    pinned = dict(line.split() for line in git("-C", "origin", "for-each-ref", "--format=%(refname:short) %(objectname)").splitlines())
                    branch = next(name for name in pinned if name.endswith("-" + run))
                    self.assertEqual({name: at for name, at in pinned.items() if name != branch},
                                     {name: at for name, at in before.items() if name != branch})  # no other run's branch moves
                    if attempt in (2, 3):
                        self.assertEqual(pinned, before)
                    base, other = (digests.split()[1], "kept") if run == "1" else ("old", digests.split()[1])
                    self.assertEqual(git("-C", "origin", "show", branch + ":deploy/templates/images.yaml"),
                                     f"images:\n  base: {base}\n  node: {other}\n")
                    # A reviewer's commit on the branch survives the job that runs again.
                    if attempt == 3:
                        git("clone", "--quiet", "--branch", branch, "origin", "review")
                        Path(tmp, "review/note").write_text("x")
                        git("-C", "review", "add", ".")
                        git("-C", "review", "commit", "--quiet", "-m", "x")
                        git("-C", "review", "push", "--quiet", "origin", branch)
                    if attempt == 4:
                        self.assertEqual(git("-C", "origin", "show", branch + ":note"), "x")
            self.assertEqual(len(pinned), 2)
            git("clone", "--quiet", "source", "bad")
            for number, digests in enumerate((
                    "", self.LINE + "x\n", self.LINE.replace("mutex-solutions", "other"),
                    self.LINE.replace("sandbox-base", "sandbox-node"), self.LINE.split("@")[0] + "\n",
                    self.LINE.replace("base ", "base: x\\n  "))):
                with self.subTest(digests=digests):
                    result, log = self.pin(Path(tmp, "bad"), digests, run=f"bad{number}")
                    self.assertEqual((result.returncode, log), (1, []))
                    self.assertIn("::error::the list of the build", result.stderr)


@unittest.skipUnless(shutil.which("node"), "Node.js required")
class SecuritySummaryArtifactTests(unittest.TestCase):
    """The security summary picks one report artifact per name: after "Re-run failed jobs" the run lists the failed
    attempt's artifact next to the rerun's, of the same name, and the newer one is the report."""
    SHA = "a" * 40

    def select(self, artifacts):
        steps = workflow("security-scan.yml")["jobs"]["render-comment"]["steps"]
        script = next(s for s in steps if s.get("id") == "artifacts")["with"]["script"]
        harness = (
            "const out = {}; const core = {setOutput: (k, v) => { out[k] = v; }};"
            f"const context = {{payload: {{pull_request: {{head: {{sha: '{self.SHA}'}}}}}}, repo: {{}}, runId: 1}};"
            f"const github = {{paginate: async () => {json.dumps(artifacts)}, rest: {{actions: {{}}}}}};"
            "(async () => {" + script + "})().then(() => console.log(JSON.stringify(out)),"
            " e => { console.error(e.message); process.exit(1); });")
        done = subprocess.run(["node", "-e", harness], capture_output=True, text=True, check=True)
        return json.loads(done.stdout)

    def test_a_rerun_leg_replaces_the_report_of_its_failed_attempt(self):
        name = f"security-sandbox-runtime-{self.SHA}"
        out = self.select([
            {"id": 7, "name": name, "created_at": "2026-12-10T09:03:34Z", "size_in_bytes": 1, "expired": False},
            {"id": 9, "name": name, "created_at": "2026-12-10T08:50:02Z", "size_in_bytes": 1, "expired": False},
            {"id": 5, "name": f"security-api-{self.SHA}", "created_at": "2026-12-10T08:35:13Z", "size_in_bytes": 1,
             "expired": False},
            {"id": 6, "name": "unrelated", "created_at": "2026-12-10T09:00:00Z", "size_in_bytes": 1, "expired": False},
        ])
        self.assertEqual(sorted(out["ids"].split(",")), ["5", "7"])
        self.assertEqual(out["count"], "2")


class MigrationToolTests(unittest.TestCase):
    def test_the_tested_cd_is_published_only_on_request_from_main(self):
        flow = workflow("migration-tool.yml")
        self.assertEqual(set(flow["on"]), {"pull_request", "workflow_dispatch"})
        self.assertIs(flow["on"]["workflow_dispatch"]["inputs"]["publish"]["default"], False)
        jobs = flow["jobs"]
        self.assertEqual({job["runs-on"] for job in jobs.values()}, {"ubuntu-24.04"})
        self.assertEqual(flow["permissions"], {"contents": "read"})
        for job in ("publish", "attest"):
            self.assertEqual(jobs[job]["if"], "github.event_name == 'workflow_dispatch' && inputs.publish && "
                             "github.repository == 'mutex-solutions/proxcloud' && github.ref == 'refs/heads/main'")
            self.assertIn("build", needs_of(jobs[job]))
            self.assertIn("needs.build.outputs.sums", str(jobs[job]))
        self.assertIn("publish", needs_of(jobs["attest"]))
        self.assertIn("actions/attest-build-provenance@", str(jobs["attest"]))
        self.assertIn("gh attestation verify", str(jobs["attest"]))

    def test_the_live_root_has_the_release_scan_and_an_sbom(self):
        flow = workflow("migration-tool.yml")
        expected = {k: v for k, v in workflow("security-scan.yml")["env"].items() if k.startswith("TRIVY_")}
        self.assertEqual({k: v for k, v in flow["env"].items() if k.startswith("TRIVY_")}, expected)
        script = "\n".join(step.get("run", "") for step in flow["jobs"]["build"]["steps"])
        for part in ("images/migrate/smoke.py", "--ignore-unfixed=false", "--exit-on-eol 1", "--severity HIGH,CRITICAL",
                     "check_scan_report.py --db-metadata", "--expected-image-id", "--format cyclonedx",
                     "sha256sum pc-migrate.iso packages.tsv sbom.cdx.json"):
            self.assertIn(part, script)
        recipe = (ROOT / "images/migrate/Containerfile").read_text()
        self.assertRegex(recipe, r"FROM debian:trixie-slim@sha256:[0-9a-f]{64}\n")
        self.assertRegex(recipe, r"snapshot=\d{8}T\d{6}Z;")
        for helper in ("rhsrvany.exe", "pnp_wait.exe"):
            self.assertIn("test -s /usr/share/virt-tools/" + helper, recipe)


class AutoscalerImageTests(unittest.TestCase):
    """A Kubernetes minor the product has node images for, or whose release the BOM names, has a pinned autoscaler image
    in the cluster chart. The chart itself renders a guess for a missing one, because a failed render would stop ArgoCD
    in the middle of a customer's upgrade: this is the place that says no."""

    def test_every_offered_minor_has_an_autoscaler_image(self):
        images = yaml.safe_load((ROOT / "deploy/charts/proxmox-kamaji-cluster/values.yaml").read_text())["autoscaler"]["images"]
        offered = re.search(r"^K8S_VERSIONS = \((.+)\)$", (ROOT / "images/vm_publish_stage.py").read_text(), flags=re.M).group(1)
        versions = re.findall(r'"([0-9.]+)"', offered)
        versions.append(yaml.safe_load((ROOT / "deploy/platform/platform-bom.yaml").read_text())["kubernetes"]["version"])
        self.assertGreater(len(versions), 1)
        missing = {v.rsplit(".", 1)[0] for v in versions} - {k for k, ref in images.items() if "@sha256:" in ref}
        self.assertEqual(missing, set(), "autoscaler.images of the cluster chart has no image for these minors: add it with "
                                         "its node image in test/autoscaler and its job in autoscaler.yml")


if __name__ == "__main__":
    unittest.main(verbosity=2)
