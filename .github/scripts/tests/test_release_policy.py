#!/usr/bin/env python3
"""Data-only release policy, installer version floor and app release contract tests.

Uses the installer lane's existing Python/PyYAML; no subprocesses, publication,
package installation, registry probes, Ansible execution or cluster access.
"""
import contextlib
import copy
import importlib.util
import io
from pathlib import Path
import re
import unittest
from unittest import mock
import urllib.parse

import yaml


ROOT = Path(__file__).resolve().parents[3]


def load_module(name, relative_path):
    spec = importlib.util.spec_from_file_location(name, ROOT / relative_path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


policy = load_module("release_policy", ".github/scripts/release_policy.py")
jobs = load_module("installer_jobs", "installer/filter_plugins/jobs.py")


def read_yaml(relative_path):
    return yaml.safe_load((ROOT / relative_path).read_text(encoding="utf-8"))


def nightly_run(conclusion="failure", attempt=1, run_id=4711, event="schedule", created="2026-12-04T19:41:00Z",
                branch="main"):
    return {"id": run_id, "conclusion": conclusion, "run_attempt": attempt, "created_at": created, "event": event,
            "head_branch": branch, "html_url": "https://github.com/o/r/actions/runs/%d" % run_id}


RUNS = "/repos/o/r/actions/workflows/test.yml/runs?branch=main&event=%s&status=completed&per_page=%d"
SCHEDULED, BY_HAND = RUNS % ("schedule", 1), RUNS % ("workflow_dispatch", 100)
SINCE = "&created=%3E%3D"  # created>=, URL-encoded


def runs_by_event(schedule=(), dispatch=(), comments=(), total=None):
    """get(path) as the API answers: the newest of `schedule`, the runs of `dispatch` created at or after the bound
    of the query (every one without a bound), total_count (`total` when given), and the comments on other paths."""
    def get(path):
        if path == SCHEDULED:
            return {"workflow_runs": list(schedule)[:1]}
        if path.startswith(BY_HAND):
            bound = path[len(BY_HAND):]
            assert bound == "" or bound.startswith(SINCE), path
            bound = urllib.parse.unquote(bound[len(SINCE):])
            runs = [run for run in dispatch if run["created_at"] >= bound]
            return {"total_count": len(runs) if total is None else total, "workflow_runs": runs}
        return list(comments)
    return get


def comment(body, association="MEMBER", user_type="User"):
    return {"body": body, "author_association": association, "user": {"type": user_type}}


class NightlyGateTests(unittest.TestCase):
    def test_a_green_first_attempt_passes_without_reading_comments(self):
        for runs, by_hand in (({"schedule": [nightly_run("success")]}, BY_HAND + SINCE + "2026-12-04T19%3A41%3A00Z"),
                              ({"dispatch": [nightly_run("success", event="workflow_dispatch")]}, BY_HAND)):
            with self.subTest(runs=runs):
                get = mock.Mock(side_effect=runs_by_event(**runs))
                self.assertIsNone(policy.check_nightly("o/r", get))
                # The runs by hand since the newest scheduled run (all without one), on one page of 100.
                self.assertEqual([call.args[0] for call in get.call_args_list], [SCHEDULED, by_hand])

    def test_a_run_by_hand_never_clears_a_red_run(self):
        red_night = nightly_run("failure", created="2026-12-03T19:41:07Z")
        green_by_hand = nightly_run("success", run_id=4800, event="workflow_dispatch", created="2026-12-04T01:02:03Z")
        why = policy.check_nightly("o/r", runs_by_event([red_night], [green_by_hand]))
        self.assertIn("runs/4711 is failure", why)
        self.assertIn("triage-verdict: 4711 ", why)
        night_verdict = comment("triage-verdict: 4711 test defect, fixed in #700")
        self.assertIsNone(policy.check_nightly("o/r", runs_by_event([red_night], [green_by_hand], [night_verdict])))
        # With no scheduled run, every run by hand counts: a green one after a red one does not clear it.
        red_by_hand = nightly_run("failure", run_id=4800, event="workflow_dispatch", created="2026-12-04T01:02:03Z")
        green_later = nightly_run("success", run_id=4900, event="workflow_dispatch", created="2026-12-04T06:00:00Z")
        why = policy.check_nightly("o/r", runs_by_event(dispatch=[green_later, red_by_hand]))
        self.assertIn("runs/4800 is failure", why)
        verdict = comment("triage-verdict: 4800 mirror: the package step failed three times, no test ran")
        self.assertIsNone(policy.check_nightly("o/r", runs_by_event(dispatch=[green_later, red_by_hand],
                                                                    comments=[verdict])))

    def test_a_newer_scheduled_run_clears_a_red_run(self):
        green_night = nightly_run("success", created="2026-12-04T19:41:07Z")
        red_by_hand = nightly_run("failure", run_id=4800, event="workflow_dispatch", created="2026-12-04T01:02:03Z")
        self.assertIsNone(policy.check_nightly("o/r", runs_by_event([green_night], [red_by_hand])))
        # A red run by hand after the night refuses the tag, as a red night does, until a verdict names it.
        red_later = nightly_run("failure", run_id=4900, event="workflow_dispatch", created="2026-12-04T21:00:00Z")
        why = policy.check_nightly("o/r", runs_by_event([green_night], [red_by_hand, red_later]))
        self.assertIn("runs/4900 is failure", why)
        self.assertNotIn("4800", why)
        verdict = comment("triage-verdict: 4900 mirror: the package step failed three times, no test ran")
        self.assertIsNone(policy.check_nightly("o/r", runs_by_event([green_night], [red_later], [verdict])))

    def test_every_red_run_judged_needs_its_own_verdict(self):
        red_night = nightly_run("failure", created="2026-12-03T19:41:07Z")
        red_by_hand = nightly_run("failure", run_id=4800, event="workflow_dispatch", created="2026-12-04T01:02:03Z")
        night_verdict = comment("triage-verdict: 4711 test defect, fixed in #700")
        get = mock.Mock(side_effect=runs_by_event([red_night], [red_by_hand], [night_verdict]))
        why = policy.check_nightly("o/r", get)
        self.assertIn("runs/4800 is failure", why)
        self.assertNotIn("runs/4711", why)
        # The comments are read since the oldest red run.
        self.assertEqual(get.call_args_list[2].args[0],
                         "/repos/o/r/issues/comments?since=2026-12-03T19%3A41%3A07Z&per_page=100&page=1")
        both = [night_verdict, comment("triage-verdict: 4800 the same test defect")]
        self.assertIsNone(policy.check_nightly("o/r", runs_by_event([red_night], [red_by_hand], both)))

    def test_more_runs_by_hand_than_one_page_refuses(self):
        green_night = nightly_run("success", created="2026-12-04T19:41:07Z")
        green_by_hand = nightly_run("success", run_id=4800, event="workflow_dispatch", created="2026-12-04T21:00:00Z")
        for schedule in ([green_night], []):
            with self.subTest(scheduled=bool(schedule)):
                why = policy.check_nightly("o/r", runs_by_event(schedule, [green_by_hand], total=101))
                self.assertIn("101 completed runs", why)
                self.assertIsNone(policy.check_nightly("o/r", runs_by_event(schedule, [green_by_hand], total=1)))

    def test_a_run_of_another_branch_or_event_never_counts(self):
        # The queries ask for main and the event; a run the API returns anyway is not read.
        red_night = nightly_run("failure", created="2026-12-03T19:41:07Z")
        for branch, event in (("fix/nightly", "workflow_dispatch"), ("v0.14.0-rc.1", "workflow_dispatch"),
                              ("main", "push"), ("main", "pull_request"), ("main", "schedule")):
            stray = nightly_run("success", run_id=4800, event=event, branch=branch, created="2026-12-04T01:00:00Z")
            with self.subTest(branch=branch, event=event):
                if event != "schedule":  # a schedule run in the answer of the workflow_dispatch query
                    self.assertIn("no nightly run", policy.check_nightly("o/r", runs_by_event([stray])))
                self.assertIn("no nightly run", policy.check_nightly("o/r", runs_by_event(dispatch=[stray])))
                self.assertIn("runs/4711 is failure", policy.check_nightly("o/r", runs_by_event([red_night], [stray])))

    def test_a_red_or_rerun_night_needs_a_verdict_that_names_it(self):
        verdict = "triage-verdict: 4711 mirror: the package step failed three times, no test ran"
        for run in (nightly_run("failure"), nightly_run("cancelled"), nightly_run("timed_out"),
                    nightly_run("success", attempt=2)):  # a rerun that turned green is not a verdict
            with self.subTest(conclusion=run["conclusion"], attempt=run["run_attempt"]):
                self.assertIn("no triage verdict names it", policy.nightly_verdict(run, []))
                self.assertIsNone(policy.nightly_verdict(run, [comment("Looked at it.\n" + verdict)]))
        run = nightly_run()
        for refused in (comment(verdict, association="CONTRIBUTOR"), comment(verdict, association="NONE"),
                        comment(verdict, user_type="Bot"),
                        comment("triage-verdict: 4712 another run"),         # names another run
                        comment("triage-verdict: 4711"),                     # no verdict after the id
                        comment("> " + verdict),                             # a quote of someone's verdict
                        comment("see `triage-verdict: 4711 x` in the issue"),  # not at the start of a line
                        comment("triage-verdict: 47110 a longer id")):
            with self.subTest(body=refused["body"], who=refused["author_association"]):
                self.assertIsNotNone(policy.nightly_verdict(run, [refused]))
        self.assertIn("gh workflow run test.yml --ref main", policy.nightly_verdict(None, []))

    def test_comments_are_read_since_the_run_on_every_page(self):
        pages = {1: [comment("x")] * 100, 2: [comment("triage-verdict: 4711 test defect, fixed in #700")]}
        calls = []

        def get(path):
            calls.append(path)
            if "/actions/" in path:
                return runs_by_event([nightly_run()])(path)
            return pages[int(path.rsplit("page=", 1)[1])]

        self.assertIsNone(policy.check_nightly("o/r", get))
        self.assertEqual(calls[2:], ["/repos/o/r/issues/comments?since=2026-12-04T19%3A41%3A00Z&per_page=100&page=1",
                                     "/repos/o/r/issues/comments?since=2026-12-04T19%3A41%3A00Z&per_page=100&page=2"])
        self.assertIn("no nightly run", policy.check_nightly("o/r", runs_by_event()))

    def test_main_fails_closed(self):
        for result, code in ((None, 0), ("red", 1)):
            with mock.patch.object(policy, "check_nightly", return_value=result), \
                    mock.patch.object(policy.sys, "argv", ["release_policy.py", "nightly"]), \
                    mock.patch.dict(policy.os.environ, {"GITHUB_REPOSITORY": "o/r"}), \
                    contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
                self.assertEqual(policy.main(), code)
        with mock.patch.object(policy, "github_get", side_effect=OSError("network")), \
                mock.patch.object(policy.sys, "argv", ["release_policy.py", "nightly"]), \
                mock.patch.dict(policy.os.environ, {"GITHUB_REPOSITORY": "o/r", "GH_TOKEN": "t"}), \
                contextlib.redirect_stderr(io.StringIO()) as err:
            self.assertEqual(policy.main(), 1)
        self.assertIn("could not be read", err.getvalue())


class ReleasePolicyTests(unittest.TestCase):
    def test_stable_is_explicitly_latest_not_prerelease(self):
        for tag in ("v0.4.0", "v1.2.3", "v10.20.30"):
            with self.subTest(tag=tag):
                self.assertEqual(policy.release_policy(tag), {
                    "tag": tag, "version": tag[1:], "flags": ["--latest"],
                })

    def test_rc_is_explicitly_prerelease_and_never_latest(self):
        for tag in ("v0.4.0-rc.1", "v1.2.3-rc.0", "v1.2.3-rc.10"):
            with self.subTest(tag=tag):
                self.assertEqual(policy.release_policy(tag), {
                    "tag": tag, "version": tag[1:],
                    "flags": ["--prerelease", "--latest=false"],
                })

    def test_malformed_or_non_app_release_tags_fail_closed(self):
        for tag in (None, "", "0.4.0", "v0.4", "v0.4.0.1", "v01.4.0", "v0.04.0", "v0.4.00",
                    "v0.4.0-rc", "v0.4.0-rc.01", "v0.4.0-rc.-1", "v0.4.0-RC.1",
                    "v0.4.0-alpha.1", "v0.4.0+build.1", "v0.4.0-rc.1+build.1",
                    "v0.4.0\n", "v0.4.0-rc.1\r\n", "v0.4.0\nflags=--latest",
                    " v0.4.0", "v0.4.0 ", "v0.4.0;echo bad", "v0.4.0-rc.$(id)",
                    "v０.4.0", "database-cluster-v0.5.1"):
            with self.subTest(tag=tag):
                with self.assertRaises(ValueError):
                    policy.release_policy(tag)

    def test_main_reads_environment_and_emits_only_validated_outputs(self):
        output = io.StringIO()
        with mock.patch.dict(policy.os.environ, {"GITHUB_REF_NAME": "v0.4.0-rc.1"}, clear=True):
            with contextlib.redirect_stdout(output):
                self.assertEqual(policy.main(), 0)
        self.assertEqual(output.getvalue(),
                         "tag=v0.4.0-rc.1\nversion=0.4.0-rc.1\nflags=--prerelease --latest=false\n")

    def test_invalid_environment_emits_no_step_outputs_or_untrusted_tag(self):
        for tag in ("", "v0.4.0\n::notice::injected", "v0.4.0-rc.01"):
            with self.subTest(tag=tag):
                output, errors = io.StringIO(), io.StringIO()
                with mock.patch.dict(policy.os.environ, {"GITHUB_REF_NAME": tag}, clear=True):
                    with contextlib.redirect_stdout(output), contextlib.redirect_stderr(errors):
                        self.assertEqual(policy.main(), 1)
                self.assertEqual(output.getvalue(), "")
                self.assertIn("::error::app release tag must be", errors.getvalue())
                self.assertNotIn("::notice::", errors.getvalue())


class InstallerReleaseFloorTests(unittest.TestCase):
    def setUp(self):
        self.config = read_yaml("installer/playbooks/group_vars/all/defaults.yml")["pc_defaults"]
        self.config["images"]["build"] = False

    def test_valid_semver_uses_broker_free_base_floor_not_stable_precedence(self):
        # Any valid prerelease of the broker-free base is eligible, not only RCs.
        # This syntax check is deliberately not proof the named artifact exists.
        for release in ("v0.4.0-rc.1", "0.4.0-rc.10", "v0.4.0", "0.4.1", "v1.0.0",
                        "v0.4.0-alpha", "v0.4.0-alpha.0", "v0.4.0-0", "v0.4.0-01a",
                        "v0.4.0+build.01", "v0.4.0-rc.1+build.001"):
            with self.subTest(release=release):
                self.assertEqual(jobs.jobs_config_problem(self.config, release), "")

    def test_old_broker_releases_and_malformed_semver_are_refused(self):
        for release in ("v0.3.29", "v0.3.999-rc.1+build.1", "", "dev-abcdef0", "v0.4", "v0.4.0.1",
                        "v00.4.0", "v0.04.0", "v0.4.00", "v0.4.0-rc.01", "v0.4.0-00",
                        "v0.4.0-alpha.01", "v0.4.0-rc..1", "v0.4.0-", "v0.4.0+",
                        "v0.4.0+build..1", "v0.4.0+build_1", "v0.4.0++build", "v0.4.0-rc.1+build/1",
                        "v0.4.0\n", "v0.4.0-rc.1\r\n", "v0.4.0\nother=value", " v0.4.0", "v0.4.0 ", "v０.4.0"):
            with self.subTest(release=release):
                self.assertIn("published broker-free release", jobs.jobs_config_problem(self.config, release))

    def test_source_builds_remain_possible_before_publication(self):
        self.config["images"]["build"] = True
        self.assertEqual(jobs.jobs_config_problem(self.config, "unpublished-checkout"), "")

    def test_rc_does_not_bypass_existing_worker_duration_and_database_guards(self):
        cases = [
            ("jobs", "worker_concurrency", 0), ("jobs", "worker_concurrency", 17),
            ("jobs", "worker_concurrency", True), ("jobs", "poll_interval", "99ms"),
            ("jobs", "poll_interval", "61s"), ("jobs", "lease_duration", "9s"),
            ("jobs", "lease_duration", "11m"), ("jobs", "scheduler_enabled", "false"),
            ("jobs", "debug_triggers", "true"), ("database", "instances", 0),
            ("database", "status_read_replica", True), ("images", "build", "false"),
        ]
        for section, key, value in cases:
            with self.subTest(section=section, key=key, value=value):
                config = copy.deepcopy(self.config)
                config[section][key] = value
                self.assertIn(section + "." + key, jobs.jobs_config_problem(config, "v0.4.0-rc.1"))


class ReleaseContractTests(unittest.TestCase):
    def test_chart_images_and_installer_pin_exact_same_stable_release(self):
        chart = read_yaml("deploy/charts/proxcloud/Chart.yaml")
        versions = read_yaml("installer/playbooks/group_vars/all/versions.yml")["pc_versions"]
        self.assertEqual(chart["version"], "0.14.0")
        self.assertEqual(chart["appVersion"], "v0.14.0")
        self.assertEqual(versions["proxcloud"], chart["appVersion"])
        pinned = policy.release_policy(versions["proxcloud"])
        self.assertEqual(pinned["version"], chart["version"])
        # The pinned app release is stable: published as latest, never a prerelease.
        self.assertEqual(pinned["flags"], ["--latest"])
        # The Docker Compose install (deploy/compose) defaults to the same release, in one place.
        compose_script = (ROOT / "deploy/compose/proxcloud-up.sh").read_text(encoding="utf-8")
        self.assertEqual(re.findall(r'(?m)^DEFAULT_VERSION="([^"]*)"$', compose_script), [chart["appVersion"]])
        compose_file = (ROOT / "deploy/compose/compose.yaml").read_text(encoding="utf-8")
        self.assertEqual(set(re.findall(r"proxcloud-(?:api|web|admin):(\S+)", compose_file)),
                         {"${PROXCLOUD_VERSION:?run", "${PROXCLOUD_VERSION}"})
        defaults = read_yaml("installer/playbooks/group_vars/all/defaults.yml")["pc_defaults"]
        self.assertIs(defaults["images"]["build"], True)
        self.assertIs(defaults["jobs"]["scheduler_enabled"], False)
        self.assertIs(defaults["jobs"]["debug_triggers"], False)

    def test_managed_chart_versions_stay_independent(self):
        self.assertEqual(read_yaml("deploy/charts/database-cluster/Chart.yaml")["version"], "0.5.2")
        self.assertEqual(read_yaml("deploy/charts/proxmox-kamaji-cluster/Chart.yaml")["version"], "0.1.20")
        self.assertEqual(read_yaml("deploy/charts/proxcloud-sandbox/Chart.yaml")["version"], "0.2.2")

    def test_charts_readme_names_the_source_versions(self):
        # deploy/charts/README.md's "current source versions" sentence is the operator's reading of Chart.yaml.
        readme = re.sub(r"\s+", " ", (ROOT / "deploy/charts/README.md").read_text(encoding="utf-8"))
        sentence = readme[readme.index("The current source versions are"):][:200]
        for name, chart in [("database", "database-cluster"), ("Kubernetes", "proxmox-kamaji-cluster"),
                            ("platform", "proxcloud-platform"), ("sandbox", "proxcloud-sandbox")]:
            version = read_yaml(f"deploy/charts/{chart}/Chart.yaml")["version"]
            self.assertIn(f"{name} `{version}`", sentence)

    def test_chart_goldens_render_with_the_helm_that_made_them(self):
        # The goldens compare helm template output byte for byte; an unpinned setup-helm takes the latest Helm.
        golden_test = (ROOT / "internal/cloud/kamaji/chart_golden_test.go").read_text(encoding="utf-8")
        made_with = re.findall(r'(?m)^const goldenHelm = "(v[0-9.]+)"', golden_test)
        steps = read_yaml(".github/workflows/test.yml")["jobs"]["go-test"]["steps"]
        helm = next(step for step in steps if step.get("uses", "").startswith("azure/setup-helm@"))
        self.assertEqual(made_with, [helm.get("with", {}).get("version")])

    def test_image_and_app_chart_publication_validate_before_effects(self):
        build = read_yaml(".github/workflows/docker.yml")["jobs"]["build"]["steps"]
        compute = next(step for step in build if step.get("id") == "meta")
        push = next(step for step in build if step.get("name") == "Build")
        self.assertLess(build.index(compute), build.index(push))
        self.assertIn('if [ "$GITHUB_REF_TYPE" = "tag" ]; then', compute["run"])
        self.assertIn('python3 .github/scripts/release_policy.py >> "$GITHUB_OUTPUT"', compute["run"])
        self.assertNotIn("${{ github.ref_name }}", compute["run"])
        publish = read_yaml(".github/workflows/helm.yml")["jobs"]["publish"]["steps"]
        validate = next(step for step in publish if step.get("id") == "policy")
        login = next(step for step in publish if step.get("name") == "ghcr login")
        package = next(step for step in publish if step.get("name") == "Package + publish chart at the tag version")
        self.assertLess(publish.index(validate), publish.index(login))
        self.assertLess(publish.index(validate), publish.index(package))
        self.assertEqual(validate["env"]["GITHUB_REF_NAME"], "${{ github.ref_name }}")
        self.assertEqual(validate["run"], 'python3 .github/scripts/release_policy.py >> "$GITHUB_OUTPUT"')
        self.assertEqual(package["env"]["RELEASE_TAG"], "${{ steps.policy.outputs.tag }}")
        self.assertEqual(package["env"]["RELEASE_VERSION"], "${{ steps.policy.outputs.version }}")
        self.assertIn('--app-version "$RELEASE_TAG"', package["run"])
        self.assertNotIn("${{", package["run"])

    def test_images_are_fresh_and_scanned_before_the_push(self):
        # A cached `RUN apk upgrade` layer shipped fixed OpenSSL CVEs in v0.13.0-rc.1 that security-scan.yml, built
        # without the cache, never saw: the final stage is never cached, and what is pushed passed the same gate.
        ci_changes = load_module("ci_changes", ".github/scripts/ci_changes.py")
        build = read_yaml(".github/workflows/docker.yml")["jobs"]["build"]
        steps, names = build["steps"], [step.get("name") for step in build["steps"]]
        image = steps[names.index("Build")]["with"]
        self.assertEqual((image["pull"], image["no-cache-filters"], image["load"]), (True, "runtime", True))
        self.assertNotIn("push", image)
        published = {dockerfile for dockerfile, _, _, name in ci_changes.IMAGES.values() if name}
        self.assertEqual(len(published), 4)  # web/Dockerfile builds both consoles
        for dockerfile in published:
            froms = re.findall(r"^FROM (.+)$", (ROOT / dockerfile).read_text(encoding="utf-8"), re.MULTILINE)
            self.assertTrue(froms[-1].endswith(" AS runtime"), dockerfile)
        # The Trivy release and the commands of security-scan.yml, the scanned image ID, then login and push.
        scan_workflow = read_yaml(".github/workflows/security-scan.yml")
        trivy = lambda env: {k: v for k, v in env.items() if k.startswith("TRIVY_")}
        self.assertEqual(len(trivy(build["env"])), 4)
        self.assertEqual(trivy(build["env"]), trivy(scan_workflow["env"]))
        reference = {step.get("name"): step.get("run") for step in scan_workflow["jobs"]["scan"]["steps"]}
        for name in ("Download and verify official Trivy release before extracting binary",
                     "Download fresh vulnerability database"):
            self.assertEqual(steps[names.index(name)]["run"], reference[name])
        scan = "Scan actual local image including unfixed vulnerabilities"
        self.assertEqual(steps[names.index(scan)]["run"].replace('"$LOCAL_IMAGE"', '"security-scan:${SOURCE_SHA}"'),
                         reference[scan])
        gate = "Fail closed on malformed reports, stale DB, EOL, or fixable HIGH/CRITICAL"
        self.assertIn('--expected-image-id "$(<result/image-id.txt)" result/scan.json', steps[names.index(gate)]["run"])
        self.assertNotIn("if", steps[names.index(gate)])
        login, push = names.index("Log in to ghcr.io"), names.index("Push the scanned image")
        self.assertLess(names.index("Build"), names.index(scan))
        self.assertLess(names.index(scan), names.index(gate))
        self.assertLess(names.index(gate), login)
        self.assertLess(login, push)
        self.assertEqual(steps[push]["run"], 'docker push "$LOCAL_IMAGE"')

    def test_images_and_release_wait_for_the_bom_gate(self):
        jobs = read_yaml(".github/workflows/docker.yml")["jobs"]
        gate = jobs["bom-verify"]
        self.assertNotIn("if", gate)  # a skipped job would skip the build that needs it
        # Read-only: the reads beyond contents are the nightly gate's (runs, issue and pull request comments).
        self.assertEqual(gate["permissions"], {"contents": "read", "actions": "read", "issues": "read",
                                               "pull-requests": "read"})
        step = next(s for s in gate["steps"] if s.get("run") == "python3 .github/scripts/bom_verify.py --release")
        self.assertEqual(step["if"], "github.ref_type == 'tag'")
        # The BOMs of earlier releases, which the images embed for the platforms those releases installed.
        previous = next(s for s in gate["steps"] if "deploy/platform/previous/*.yaml" in s.get("run", ""))
        self.assertEqual(previous["if"], "github.ref_type == 'tag'")
        self.assertIn('bom_verify.py --release --bom "$bom"', previous["run"])
        self.assertIn("bom-verify", jobs["build"]["needs"])
        self.assertEqual(jobs["release"]["needs"], ["changes", "build"])
        self.assertNotIn("secrets.", str(gate))
        # helm.yml is a separate workflow: its app chart publication runs the same gate before it logs in or pushes.
        publish = read_yaml(".github/workflows/helm.yml")["jobs"]["publish"]["steps"]
        chart_gate = next(s for s in publish if s.get("run") == "python3 .github/scripts/bom_verify.py --release")
        self.assertNotIn("if", chart_gate)
        for name in ("ghcr login", "Package + publish chart at the tag version"):
            later = next(s for s in publish if s.get("name") == name)
            self.assertLess(publish.index(chart_gate), publish.index(later))
        self.assertIn("helm push", later["run"])

    def test_a_tag_waits_for_a_green_or_triaged_nightly(self):
        # docker.yml's bom-verify job (which every image build and the Release wait for) and helm.yml's chart
        # publication refuse a tag while the newest nightly run is red without a triage verdict.
        nightly = "python3 .github/scripts/release_policy.py nightly"
        gate = read_yaml(".github/workflows/docker.yml")["jobs"]["bom-verify"]["steps"]
        step = next(s for s in gate if s.get("run") == nightly)
        self.assertEqual(step["if"], "github.ref_type == 'tag'")
        self.assertEqual(step["env"], {"GH_TOKEN": "${{ github.token }}"})
        publish = read_yaml(".github/workflows/helm.yml")["jobs"]
        steps = publish["publish"]["steps"]
        chart_step = next(s for s in steps if s.get("run") == nightly)
        self.assertNotIn("if", chart_step)
        self.assertLess(steps.index(chart_step), steps.index(next(s for s in steps if s.get("name") == "ghcr login")))
        for name in ("actions", "issues", "pull-requests"):
            self.assertEqual(publish["publish"]["permissions"][name], "read")

    def test_release_job_uses_validated_environment_and_array_flags(self):
        workflow = read_yaml(".github/workflows/docker.yml")
        steps = workflow["jobs"]["release"]["steps"]
        validate = next(step for step in steps if step.get("id") == "policy")
        self.assertEqual(validate["env"]["GITHUB_REF_NAME"], "${{ github.ref_name }}")
        self.assertEqual(validate["run"], 'python3 .github/scripts/release_policy.py >> "$GITHUB_OUTPUT"')
        notes = next(step for step in steps if step.get("name") == "Assemble release notes")
        create = next(step for step in steps if step.get("name") == "Create GitHub Release")
        # docs/releases/v<version>.md is the body when the tag has it (refused when empty
        # or too long); the CHANGELOG.md section is the fallback.
        self.assertIn('notes="docs/releases/v${version}.md"', notes["run"])
        self.assertIn('-gt 120000', notes["run"])
        self.assertLess(notes["run"].index('cp "$notes" /tmp/notes.md'), notes["run"].index("CHANGELOG.md > /tmp/notes.md"))
        self.assertIn("--notes-file /tmp/notes.md", create["run"])
        self.assertIn("--generate-notes", create["run"])
        self.assertLess(steps.index(validate), steps.index(notes))
        self.assertLess(steps.index(validate), steps.index(create))
        self.assertEqual(notes["env"]["RELEASE_VERSION"], "${{ steps.policy.outputs.version }}")
        self.assertEqual(create["env"]["RELEASE_TAG"], "${{ steps.policy.outputs.tag }}")
        self.assertEqual(create["env"]["RELEASE_FLAGS"], "${{ steps.policy.outputs.flags }}")
        for step in (validate, notes, create):
            self.assertNotIn("${{", step["run"])
        self.assertIn('read -r -a release_flags <<< "$RELEASE_FLAGS"', create["run"])
        self.assertIn('"${release_flags[@]}"', create["run"])
        self.assertIn('--verify-tag', create["run"])
        self.assertNotIn("eval ", create["run"])
        test_steps = read_yaml(".github/workflows/test.yml")["jobs"]["installer"]["steps"]
        installer = next(step for step in test_steps if step.get("name") == "Check the installer")
        self.assertIn(".venv/bin/python ../.github/scripts/tests/test_release_policy.py", installer["run"])
        self.assertIn(".venv/bin/python ../.github/scripts/tests/test_release_notes.py", installer["run"])


if __name__ == "__main__":
    unittest.main(verbosity=2)
