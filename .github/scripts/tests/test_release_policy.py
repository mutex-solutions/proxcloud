#!/usr/bin/env python3
"""Release policy, release line, installer version floor and app release contract tests.

Uses the installer lane's existing Python/PyYAML; no publication, package installation, registry probes, Ansible
execution or cluster access. The release line checks run git in temporary repositories.
"""
import contextlib
import copy
import importlib.util
import io
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import unittest
from unittest import mock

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


LINE, SHA = "release/v0.14", "a" * 40
BY_HAND = ("/repos/o/r/actions/workflows/test.yml/runs?branch=release%2Fv0.14&event=workflow_dispatch"
           "&status=completed&head_sha=" + SHA + "&per_page=100")


def nightly_run(conclusion="failure", attempt=1, run_id=4711, event="workflow_dispatch",
                created="2026-12-04T19:41:00Z", branch=LINE, sha=SHA):
    return {"id": run_id, "conclusion": conclusion, "run_attempt": attempt, "created_at": created, "event": event,
            "head_branch": branch, "head_sha": sha, "html_url": "https://github.com/o/r/actions/runs/%d" % run_id}


def answers(runs=(), comments=(), total=None):
    """get(path) as the API answers: `runs` for the one query of the gate, the comments on the other paths."""
    def get(path):
        if path == BY_HAND:
            return {"total_count": len(runs) if total is None else total, "workflow_runs": list(runs)}
        assert path.startswith("/repos/o/r/issues/comments?"), path
        return list(comments)
    return get


def judge(runs=(), comments=(), total=None):
    return policy.check_nightly("o/r", answers(runs, comments, total), LINE, SHA)


def comment(body, association="MEMBER", user_type="User"):
    return {"body": body, "author_association": association, "user": {"type": user_type}}


class NightlyGateTests(unittest.TestCase):
    def test_a_green_first_attempt_at_the_tagged_commit_passes_without_reading_comments(self):
        get = mock.Mock(side_effect=answers([nightly_run("success")]))
        self.assertIsNone(policy.check_nightly("o/r", get, LINE, SHA))
        # One query: the runs started by hand on the line of the tag, at the tagged commit, on one page of 100.
        self.assertEqual([call.args[0] for call in get.call_args_list], [BY_HAND])
        self.assertEqual([policy.release_line(tag) for tag in ("v0.14.0", "v0.14.1-rc.1", "v0.14.12", "v1.2.3")],
                         [LINE, LINE, LINE, "release/v1.2"])

    def test_no_run_at_the_tagged_commit_refuses(self):
        why = judge()
        self.assertIn("no nightly run", why)
        self.assertIn("gh workflow run test.yml --ref release/v0.14", why)
        with self.assertRaises(ValueError):  # no commit read from the checkout: nothing is asked, nothing passes
            policy.check_nightly("o/r", answers([nightly_run("success", sha="")]), LINE, "")

    def test_a_run_of_main_of_another_commit_or_of_another_event_never_counts(self):
        # The query asks for the line, the event and the commit; a run the API returns anyway is not read. A green
        # run of main does not clear a tag of a line, whatever started it.
        red = nightly_run("failure")
        for branch, event, sha in (("main", "workflow_dispatch", SHA), ("main", "schedule", SHA),
                                   ("release/v0.13", "workflow_dispatch", SHA), ("v0.14.1", "workflow_dispatch", SHA),
                                   (LINE, "workflow_dispatch", "b" * 40), (LINE, "push", SHA),
                                   (LINE, "schedule", SHA), (LINE, "pull_request", SHA)):
            stray = nightly_run("success", run_id=4800, event=event, branch=branch, sha=sha)
            with self.subTest(branch=branch, event=event, sha=sha[:1]):
                self.assertIn("no nightly run", judge([stray]))
                self.assertIn("runs/4711 is failure", judge([stray, red]))

    def test_another_run_at_the_same_commit_never_clears_a_red_one(self):
        red = nightly_run("failure", run_id=4800, created="2026-12-04T01:02:03Z")
        green_later = nightly_run("success", run_id=4900, created="2026-12-04T06:00:00Z")
        why = judge([green_later, red])
        self.assertIn("runs/4800 is failure", why)
        self.assertIn("triage-verdict: 4800 ", why)
        verdict = comment("triage-verdict: 4800 mirror: the package step failed three times, no test ran")
        self.assertIsNone(judge([green_later, red], [verdict]))

    def test_every_red_run_judged_needs_its_own_verdict(self):
        older = nightly_run("failure", created="2026-12-03T19:41:07Z")
        newer = nightly_run("failure", run_id=4800, created="2026-12-04T01:02:03Z")
        first = comment("triage-verdict: 4711 test defect, fixed in #700")
        get = mock.Mock(side_effect=answers([newer, older], [first]))
        why = policy.check_nightly("o/r", get, LINE, SHA)
        self.assertIn("runs/4800 is failure", why)
        self.assertNotIn("runs/4711", why)
        # The comments are read since the oldest red run.
        self.assertEqual(get.call_args_list[1].args[0],
                         "/repos/o/r/issues/comments?since=2026-12-03T19%3A41%3A07Z&per_page=100&page=1")
        self.assertIsNone(judge([newer, older], [first, comment("triage-verdict: 4800 the same test defect")]))

    def test_more_runs_than_one_page_refuses(self):
        green = nightly_run("success")
        self.assertIn("101 completed runs", judge([green], total=101))
        self.assertIsNone(judge([green], total=1))

    def test_a_red_or_rerun_night_needs_a_verdict_that_names_it(self):
        verdict = "triage-verdict: 4711 mirror: the package step failed three times, no test ran"
        for run in (nightly_run("failure"), nightly_run("cancelled"), nightly_run("timed_out"),
                    nightly_run("success", attempt=2)):  # a rerun that turned green is not a verdict
            with self.subTest(conclusion=run["conclusion"], attempt=run["run_attempt"]):
                self.assertIn("no triage verdict names it", policy.nightly_verdict(run, []))
                self.assertIn("no triage verdict names it", judge([run]))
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

    def test_comments_are_read_since_the_run_on_every_page(self):
        pages = {1: [comment("x")] * 100, 2: [comment("triage-verdict: 4711 test defect, fixed in #700")]}
        calls = []

        def get(path):
            calls.append(path)
            if "/actions/" in path:
                return answers([nightly_run()])(path)
            return pages[int(path.rsplit("page=", 1)[1])]

        self.assertIsNone(policy.check_nightly("o/r", get, LINE, SHA))
        self.assertEqual(calls[1:], ["/repos/o/r/issues/comments?since=2026-12-04T19%3A41%3A00Z&per_page=100&page=1",
                                     "/repos/o/r/issues/comments?since=2026-12-04T19%3A41%3A00Z&per_page=100&page=2"])

    def test_main_takes_the_line_from_the_tag_and_the_commit_from_the_checkout_and_fails_closed(self):
        def run(env, **patches):
            with contextlib.ExitStack() as stack:
                for name, value in patches.items():
                    stack.enter_context(mock.patch.object(policy, name, value))
                stack.enter_context(mock.patch.object(policy.sys, "argv", ["release_policy.py", "nightly"]))
                stack.enter_context(mock.patch.dict(policy.os.environ, env, clear=True))
                stack.enter_context(contextlib.redirect_stdout(io.StringIO()))
                err = stack.enter_context(contextlib.redirect_stderr(io.StringIO()))
                return policy.main(), err.getvalue()

        env = {"GITHUB_REPOSITORY": "o/r", "GITHUB_REF_NAME": "v0.14.1-rc.1", "GH_TOKEN": "t"}
        for result, code in ((None, 0), ("red", 1)):
            check = mock.Mock(return_value=result)
            self.assertEqual(run(env, check_nightly=check, head_commit=lambda: SHA)[0], code)
            self.assertEqual(check.call_args.args, ("o/r", policy.github_get, LINE, SHA))
        code, err = run(env, github_get=mock.Mock(side_effect=OSError("network")), head_commit=lambda: SHA)
        self.assertEqual(code, 1)
        self.assertIn("could not run (OSError)", err)
        # No tag, a tag that is no release tag, a branch name: no line to judge, and nothing of the name is echoed.
        for ref in ("", "main", "release/v0.14", "v0.14.1\n::notice::injected"):
            get = mock.Mock()
            code, err = run({**env, "GITHUB_REF_NAME": ref}, github_get=get, head_commit=lambda: SHA)
            self.assertEqual((code, get.called), (1, False), ref)
            self.assertNotIn("::notice::", err)


def git(root, *args):
    return subprocess.run(("git", "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c",
                           "commit.gpgsign=false") + args, cwd=root, check=True, capture_output=True,
                          text=True).stdout.strip()


class LineRepository(unittest.TestCase):
    """A temporary repository: v0.14.0 on main, release/v0.14 cut at it, then one commit on main (0.15.0-dev).
    `origin/*` are the local branches, as a checkout with the full history has them."""

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        git(self.root, "init", "--quiet", "-b", "main")
        self.commit("0.14.0")
        git(self.root, "branch", "release/v0.14")
        self.commit("0.15.0-dev")
        self.publish()

    def commit(self, release=None, name="code.txt"):
        """One commit on the current branch: the BOM at `release`, or one more line in the file `name`."""
        if release:
            bom = self.root / policy.BOM
            bom.parent.mkdir(parents=True, exist_ok=True)
            text = (ROOT / policy.BOM).read_text(encoding="utf-8")  # the real BOM with another release line
            bom.write_text(re.sub(r"(?m)^release:\s*\S+", "release: " + release, text, count=1), encoding="utf-8")
        else:
            with open(self.root / name, "a", encoding="utf-8") as handle:
                handle.write("line\n")
        git(self.root, "add", "-A")
        git(self.root, "commit", "--quiet", "-m", release or name)
        return git(self.root, "rev-parse", "HEAD")

    def switch(self, branch, start=None):
        git(self.root, "switch", "--quiet", *(("-c", branch, start) if start else (branch,)))

    def publish(self):
        git(self.root, "fetch", "--quiet", ".", "+refs/heads/*:refs/remotes/origin/*")


class TagOnItsLineTests(LineRepository):
    def test_a_tag_on_its_line_that_names_the_boms_release_passes(self):
        self.switch("release/v0.14")
        self.assertIsNone(policy.check_line("v0.14.0", self.root))  # the cut: the commit is on main too
        self.commit("0.14.1-rc.1")
        self.publish()
        self.assertIsNone(policy.check_line("v0.14.1-rc.1", self.root))
        self.commit("0.14.1")
        self.publish()
        self.assertIsNone(policy.check_line("v0.14.1", self.root))

    def test_a_tag_on_a_commit_that_is_not_on_its_line_is_refused(self):
        self.commit("0.14.1")  # on main, with the BOM a v0.14.1 would need
        self.publish()
        self.assertIn("is not on origin/release/v0.14", policy.check_line("v0.14.1", self.root))
        # A branch made from the line that was never merged into it, and a commit the line's remote does not hold.
        self.switch("fix/x", "release/v0.14")
        self.commit("0.14.1")
        self.publish()
        self.assertIn("is not on origin/release/v0.14", policy.check_line("v0.14.1", self.root))
        self.switch("release/v0.14")
        self.commit("0.14.1")
        self.assertIn("is not on origin/release/v0.14", policy.check_line("v0.14.1", self.root))  # not pushed
        self.publish()
        self.assertIsNone(policy.check_line("v0.14.1", self.root))
        # The line of another minor: a v0.15.0 on release/v0.14 has no line, and main is not one.
        git(self.root, "switch", "--quiet", "main")
        self.assertIn("is not on origin/release/v0.15", policy.check_line("v0.15.0", self.root))

    def test_a_tag_whose_version_is_not_the_boms_is_refused(self):
        self.switch("release/v0.14")
        self.commit("0.14.1-rc.1")
        self.publish()
        for tag in ("v0.14.1", "v0.14.1-rc.2", "v0.14.0", "v0.14.2"):
            with self.subTest(tag=tag):
                self.assertIn("the BOM of the tagged commit is release 0.14.1-rc.1", policy.check_line(tag, self.root))
        self.commit("0.14.1-dev")
        self.publish()
        self.assertIn("is release 0.14.1-dev", policy.check_line("v0.14.1", self.root))
        with self.assertRaises(ValueError):
            policy.check_line("release/v0.14", self.root)

    def test_main_refuses_and_fails_closed(self):
        for result, error, code in ((None, None, 0), ("not on its line", None, 1), (None, OSError("git"), 1)):
            with mock.patch.object(policy, "check_line", return_value=result, side_effect=error) as check, \
                    mock.patch.object(policy.sys, "argv", ["release_policy.py", "line"]), \
                    mock.patch.dict(policy.os.environ, {"GITHUB_REF_NAME": "v0.14.1"}, clear=True), \
                    contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
                self.assertEqual(policy.main(), code)
                check.assert_called_once_with("v0.14.1")


class BaseCheckTests(LineRepository):
    def check(self, branch, base="release/v0.14"):
        return policy.check_base(base, git(self.root, "rev-parse", base), git(self.root, "rev-parse", branch),
                                 self.root)

    def test_the_five_cases_of_a_pull_request_into_a_line(self):
        self.switch("fix/from-line", "release/v0.14")
        self.commit()
        self.assertIsNone(self.check("fix/from-line"))                       # 1. a branch made from the line
        self.switch("fix/from-main", "main")
        self.commit()
        self.assertIn("commits of main", self.check("fix/from-main"))        # 2. made from main after the cut
        self.switch("fix/merged-main", "fix/from-line")
        git(self.root, "merge", "--quiet", "--no-edit", "main")
        self.assertIn("commits of main", self.check("fix/merged-main"))      # 3. from the line, main merged in
        git(self.root, "switch", "--quiet", "main")
        late = self.commit(name="late.txt")
        self.publish()
        self.switch("pick/late", "release/v0.14")
        git(self.root, "cherry-pick", "-x", late)
        self.assertIsNone(self.check("pick/late"))                           # 4. a pick, on a branch from the line
        git(self.root, "rebase", "--quiet", "--onto", "release/v0.14", "main", "fix/from-main")
        self.assertIsNone(self.check("fix/from-main"))                       # 5. case 2 after git rebase --onto

    def test_after_a_forward_merge_the_line_still_takes_its_own_branches_only(self):
        self.switch("release/v0.14")
        self.commit(name="fix.txt")
        git(self.root, "switch", "--quiet", "main")
        git(self.root, "merge", "--quiet", "--no-ff", "--no-edit", "release/v0.14")
        self.publish()
        self.switch("fix/next", "release/v0.14")
        self.commit(name="fix.txt")
        self.assertIsNone(self.check("fix/next"))
        self.switch("fix/from-main", "main")
        self.commit()
        self.assertIn("commits of main", self.check("fix/from-main"))

    def test_only_a_pull_request_into_a_line_is_judged_and_a_missing_commit_fails_closed(self):
        self.switch("feat/x", "main")
        self.commit()
        self.assertIsNone(self.check("feat/x", base="main"))
        self.assertIsNone(policy.check_base("", "", "", self.root))  # a push, a nightly run, a merge queue run
        for base, head in (("", "a" * 40), ("a" * 40, ""), ("--all", "a" * 40)):
            with self.assertRaises(ValueError):
                policy.check_base("release/v0.14", base, head, self.root)
        line = git(self.root, "rev-parse", "release/v0.14")
        self.assertIn("no merge base", policy.check_base("release/v0.14", line, "a" * 40, self.root))  # unknown head
        env = {"BASE_REF": "release/v0.14", "BASE_SHA": line, "HEAD_SHA": ""}
        for env, code in ((env, 1), ({}, 0), ({"BASE_REF": "main"}, 0)):
            with mock.patch.object(policy.sys, "argv", ["release_policy.py", "base"]), \
                    mock.patch.dict(policy.os.environ, env, clear=True), \
                    contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
                self.assertEqual(policy.main(), code)


class ReleaseBaseWorkflowTests(LineRepository):
    """The step of release-base.yml, run as the workflow runs it: its script, in a checkout that holds the two
    scripts, with the base and the head in the environment."""

    def setUp(self):
        super().setUp()
        self.step = read_yaml(".github/workflows/release-base.yml")["jobs"]["release-base-check"]["steps"][1]
        self.assertEqual(sorted(self.step["env"]), ["BASE_REF", "BASE_SHA", "HEAD_SHA"])
        scripts = self.root / ".github/scripts"
        scripts.mkdir(parents=True)
        for name in ("release_policy.py", "bom_verify.py"):
            shutil.copy(ROOT / ".github/scripts" / name, scripts / name)
        # Outside the commits and the branch switches of the test, as a checkout's own files are.
        with open(self.root / ".git/info/exclude", "a", encoding="utf-8") as handle:
            handle.write(".github/\n")

    def judged(self, branch, base="release/v0.14", kept=None):
        """The step for the head `branch`; `kept` is the base commit when it is not the tip of `base`."""
        env = {"PATH": os.environ["PATH"], "BASE_REF": base, "BASE_SHA": kept or git(self.root, "rev-parse", base),
               "HEAD_SHA": git(self.root, "rev-parse", branch)}
        return subprocess.run(["bash", "-e", "-o", "pipefail", "-c", self.step["run"]], cwd=self.root, env=env,
                              capture_output=True, text=True)

    def test_the_three_lineages_of_a_pull_request_into_a_line(self):
        self.switch("fix/from-line", "release/v0.14")
        self.commit()
        clean = self.judged("fix/from-line")                    # 1. a branch made from the line
        self.assertEqual((clean.returncode, clean.stderr), (0, ""))
        self.switch("fix/from-main", "main")
        self.commit()
        moved = self.judged("fix/from-main")                    # 2. made from main after the cut, base then changed
        self.assertEqual(moved.returncode, 1)
        self.assertIn("::error::the head holds commits of main that the release line lacks", moved.stderr)
        git(self.root, "switch", "--quiet", "main")
        late = self.commit(name="late.txt")
        self.publish()
        self.switch("pick/late", "release/v0.14")
        git(self.root, "cherry-pick", "-x", late)
        pick = self.judged("pick/late")                         # 3. a commit of main picked onto a branch of the line
        self.assertEqual((pick.returncode, pick.stderr), (0, ""))

    def test_a_pass_is_for_the_base_of_its_own_pull_request_only(self):
        # KNOWN LIMIT (docs/ci-release.md): the result is named by the head commit, not by the base. The next line,
        # cut from main, rightly passes the branch of main that release/v0.14 refuses.
        git(self.root, "branch", "release/v0.15", "main")
        self.switch("fix/from-main", "main")
        self.commit()
        self.assertEqual(self.judged("fix/from-main", base="release/v0.15").returncode, 0)
        self.assertEqual(self.judged("fix/from-main").returncode, 1)

    def test_the_answer_depends_on_main_and_on_the_base_commit_the_pull_request_keeps(self):
        # KNOWN LIMIT (docs/ci-release.md), written down so that its fix shows here: BASE_SHA is the tip of the
        # line on the day the pull request got its base. A head with newer commits of the line passes until the
        # line is merged into main, and the same base commit and the same head are refused after it.
        kept = git(self.root, "rev-parse", "release/v0.14")
        for branch in ("fix/merged", "fix/rebased"):
            self.switch(branch, "release/v0.14")
            self.commit(name=branch.replace("/", "-"))
        self.switch("release/v0.14")
        self.commit(name="line.txt")                                    # the line goes on
        self.switch("fix/merged")
        git(self.root, "merge", "--quiet", "--no-edit", "release/v0.14")
        git(self.root, "rebase", "--quiet", "release/v0.14", "fix/rebased")
        for branch in ("fix/merged", "fix/rebased"):
            self.assertEqual(self.judged(branch, kept=kept).returncode, 0, branch)
        self.switch("main")
        git(self.root, "merge", "--quiet", "--no-edit", "release/v0.14")  # the line merged into main
        self.publish()
        for branch in ("fix/merged", "fix/rebased"):
            refused = self.judged(branch, kept=kept)                    # a wrong refusal: the lineage is right
            self.assertEqual(refused.returncode, 1, branch)
            self.assertIn("::error::the head holds commits of main that the release line lacks", refused.stderr)
            self.assertEqual(self.judged(branch).returncode, 0, branch)  # the tip of the line would pass it

    def test_a_base_that_is_no_line_or_a_missing_commit_is_refused(self):
        self.switch("fix/from-main", "main")
        self.commit()
        against_main = self.judged("fix/from-main", base="main")  # release_policy.py alone passes this one
        self.assertEqual(against_main.returncode, 1)
        self.assertIn("a release line only", against_main.stdout)
        self.switch("fix/from-line", "release/v0.14")
        self.commit()
        env = {"PATH": os.environ["PATH"], "BASE_REF": "release/v0.14", "BASE_SHA": "", "HEAD_SHA": ""}
        self.assertEqual(subprocess.run(["bash", "-e", "-c", self.step["run"]], cwd=self.root, env=env,
                                        capture_output=True).returncode, 1)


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

    def test_a_tag_is_judged_on_its_release_line_before_any_build(self):
        # The same two jobs first ask whether the tagged commit is on release/vX.Y and the BOM names the tag's
        # version: with the full history (origin's branches), before a registry is asked and before any login.
        line = "python3 .github/scripts/release_policy.py line"
        gate = read_yaml(".github/workflows/docker.yml")["jobs"]["bom-verify"]["steps"]
        step = next(s for s in gate if s.get("run") == line)
        self.assertEqual(step["if"], "github.ref_type == 'tag'")
        publish = read_yaml(".github/workflows/helm.yml")["jobs"]["publish"]["steps"]
        chart_step = next(s for s in publish if s.get("run") == line)
        self.assertNotIn("if", chart_step)
        for steps, mine in ((gate, step), (publish, chart_step)):
            self.assertEqual(steps[0]["uses"].split("@")[0], "actions/checkout")
            self.assertEqual(steps[0]["with"]["fetch-depth"], 0)
            for later in steps:
                if "bom_verify.py --release" in later.get("run", "") or "login" in str(later):
                    self.assertLess(steps.index(mine), steps.index(later))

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
