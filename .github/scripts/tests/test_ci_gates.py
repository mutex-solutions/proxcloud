#!/usr/bin/env python3
"""The required checks and the merge queue: each gate judges every job of its workflow, a merge queue run publishes
nothing and opens no issue, the disarm workflow checks nothing out, and bom-verify.yml runs --release on
a release pull request without becoming a check the queue could wait for.

Uses the installer lane's Python/PyYAML; no network, no GitHub API.
"""
import importlib.util
from pathlib import Path
import re
import subprocess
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


# workflow -> (its required check, the jobs that report on the gate after it and judge nothing of a change).
GATES = {
    "test.yml": ("test-gate", {"nightly-issue"}),
    "docker.yml": ("docker-gate", set()),
    "security-scan.yml": ("security-gate", {"full-scan-issue", "render-comment", "comment"}),
}


class GateWiringTests(unittest.TestCase):
    def test_every_job_is_judged_by_its_gate(self):
        # ci_changes.gate judges only the jobs in `needs`: a job left out (a new shard, a new test job) would be
        # outside the required check, and nobody would notice. A job may stay out only by reporting on the gate.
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
        self.assertEqual(outputs["build"], "${{ (github.ref_type == 'tag' || github.event_name != 'push' || "
                                           "steps.filter.outputs.build == 'true') && steps.classify.outputs.images != '[]' }}")
        self.assertEqual(jobs["build"]["if"], "needs.changes.outputs.build == 'true'")
        self.assertEqual(outputs["release"], "${{ github.event_name == 'push' && github.ref_type == 'tag' }}")
        self.assertEqual(jobs["release"]["if"], "needs.changes.outputs.release == 'true'")
        self.assertNotIn("if", jobs["bom-verify"])  # always runs: `build` needs it

    def test_the_gate_judges_docker_and_test_outputs(self):
        # The gate of docker.yml on a docs-only pull request: no image to build, no tag.
        out = ci.classify(["docs/install.md"])
        needs = {"changes": {"result": "success", "outputs": {"reason": out["reason"], "images": out["images"],
                                                              "bom_verify": "true", "build": "false", "release": "false"}},
                 "bom-verify": {"result": "success"}, "build": {"result": "skipped"}, "release": {"result": "skipped"}}
        self.assertTrue(ci.gate(needs)[0])
        for job, result in (("build", "failure"), ("bom-verify", "skipped"), ("release", "cancelled")):
            bad = {**needs, job: {"result": result}}
            self.assertFalse(ci.gate(bad)[0], (job, result))
        needs["changes"]["outputs"]["build"] = "true"  # an image to build, and the build was skipped
        self.assertFalse(ci.gate(needs)[0])
        # test.yml on a pull request that touches only internal/platform: go-guest runs with go-test, so a skipped
        # go-guest fails the gate.
        out = ci.classify(["internal/platform/project/e2b.go"])
        outputs = {key: out[key] for key in ("go_test", "go_guest", "installer", "spa_smoke", "reason")}
        outputs.update(go_platform=out["go_test"], rebrand_gate="true")
        needs = {"changes": {"result": "success", "outputs": outputs},
                 **{job: {"result": "success"} for job in ("go-test", "go-guest", "go-platform", "installer",
                                                           "rebrand-gate")},
                 "spa-smoke": {"result": "skipped"}}
        self.assertEqual((outputs["go_test"], outputs["go_guest"]), ("true", "true"))
        self.assertTrue(ci.gate(needs)[0])
        self.assertFalse(ci.gate({**needs, "rebrand-gate": {"result": "skipped"}})[0])
        self.assertFalse(ci.gate({**needs, "go-guest": {"result": "skipped"}})[0])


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
        # security-scan.yml: the issue needs refs/heads/main (a queue run's ref is refs/heads/gh-readonly-queue/...),
        # the comments a pull_request event.
        scan = workflow("security-scan.yml")["jobs"]
        self.assertIn("github.ref == 'refs/heads/main'", scan["full-scan-issue"]["if"])
        for job in ("render-comment", "comment"):
            self.assertIn("github.event_name == 'pull_request'", scan[job]["if"])
        # test.yml: the only job with a write token is the nightly issue, on a nightly run of main only (schedule, or
        # started by hand); the guest image cache is written on push only.
        test = workflow("test.yml")["jobs"]
        self.assertEqual(test["nightly-issue"]["if"], "always() && (github.event_name == 'schedule' || "
                         "github.event_name == 'workflow_dispatch') && github.ref == 'refs/heads/main' && "
                         "needs.test-gate.result != 'success'")
        writers = {name for name, job in test.items() if "write" in str(job.get("permissions", {}))}
        self.assertEqual(writers, {"nightly-issue"})
        self.assertEqual(workflow("test.yml")["permissions"], {"contents": "read"})
        for step in test["go-guest"]["steps"]:
            if "cache-to" in step.get("with", {}):
                self.assertTrue(step["with"]["cache-to"].startswith("${{ github.event_name == 'push' && "))
        # Any other job with a write permission in the three workflows would need a look here.
        for name in GATES:
            for job_name, job in workflow(name)["jobs"].items():
                if "write" in str(job.get("permissions", {})):
                    self.assertIn(job_name, {"nightly-issue", "build", "release", "full-scan-issue", "comment"},
                                  f"{name}: {job_name} writes; show here that a merge queue run cannot reach it")

    def test_the_nightly_issue_names_the_verdict_the_tag_gate_reads(self):
        step = workflow("test.yml")["jobs"]["nightly-issue"]["steps"][0]
        self.assertNotIn("uses", step)
        self.assertIn("triage-verdict: ${RUN_ID} <", step["run"])  # the line release_policy.py nightly reads
        self.assertIn("A run started by hand never clears a red one", step["run"])
        self.assertIn('gh issue comment "$number"', step["run"])
        self.assertNotIn("${{", step["run"])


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


if __name__ == "__main__":
    unittest.main(verbosity=2)
