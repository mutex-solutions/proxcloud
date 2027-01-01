#!/usr/bin/env python3
"""release_issue_comments.py: which release is the previous one, which issues a release names, what is written to
them, and that a failed call leaves no issue closed without its comment.

Temporary git repositories and a fake GitHub API; no network but one server on the loopback address. What the fake
renders for a text of release_issue_comments_rendered.json is what GitHub rendered for it. Standard library only.
"""
import contextlib
import html
import http.server
import importlib.util
import io
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import threading
import unittest
from unittest import mock

ROOT = Path(__file__).resolve().parents[3]
sys.path.insert(0, str(ROOT / ".github/scripts"))
spec = importlib.util.spec_from_file_location("release_issue_comments",
                                              ROOT / ".github/scripts/release_issue_comments.py")
ric = importlib.util.module_from_spec(spec)
spec.loader.exec_module(ric)

REPO = "o/r"
RENDERED = json.loads(Path(__file__).with_name("release_issue_comments_rendered.json").read_text(encoding="utf-8"))
_REFERENCE = re.compile(r"(?:([\w.-]+/[\w.-]+)?#|https://github\.com/([\w.-]+/[\w.-]+)/issues/)([0-9]+)")


def git(root, *args):
    return subprocess.run(("git", "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c",
                           "commit.gpgsign=false", "-c", "tag.gpgsign=false") + args, cwd=root, check=True,
                          capture_output=True, text=True).stdout.strip()


class FakeGitHub:
    """api(method, path, body) over the repository at `root`, `pulls` {number: {"body", "closes": [number or
    (repository, number)]}} and `issues` {number: {"state", "state_reason", "pull_request", "comments": [{"body",
    "user", "author_association"}]}}. A commit is in the pull request its subject ends with, "(#n)", and in each
    one whose "subject" is its subject; that pull request is merged with the commit as its merge commit unless
    "merged" or "merge_commit" say otherwise; it was merged on 2026-12-01 at 10:00, last edited at "edited" (never,
    when missing), and its author is "author" (absent when missing). `unlisted` more pull requests hold
    each commit and are not in the answer. A text is rendered by `render`. A call whose method and path match
    `fail` raises, as a refused or broken call does. `writes` records every write."""

    def __init__(self, root, pulls=None, issues=None, fail=None, rendered=None):
        self.root, self.pulls, self.issues, self.fail, self.writes = root, pulls or {}, issues or {}, fail, []
        self.unlisted, self.rendered = 0, rendered or {}

    def render(self, text):
        """For a text of `rendered` {text: HTML}, alone or after the subject of a commit, that HTML. For any other
        text its paragraphs, with the link GitHub writes for a reference to an issue or a pull request that exists."""
        subject, _, rest = (text or "").partition("\n\n")
        if rest in self.rendered:
            return self.render(subject) + self.rendered[rest]
        return self.rendered.get(text) or "".join(
            '<p dir="auto">%s</p>\n' % _REFERENCE.sub(self.link, html.escape(part, quote=False)).replace("\n", "<br>\n")
            for part in (text or "").split("\n\n"))

    def link(self, found):
        repo, number = found[1] or found[2] or REPO, int(found[3])
        known = self.issues.get(number) or {}
        if repo == REPO and not known and number not in self.pulls:
            return found[0]  # nothing has that number: no link
        kind = "pull" if repo == REPO and (number in self.pulls or known.get("pull_request")) else "issues"
        return '<a class="issue-link js-issue-link" href="https://github.com/%s/%s/%d">%s</a>' % (
            repo, kind, number, found[0])

    def __call__(self, method, path, body=None):
        if self.fail and self.fail[0] == method and path.endswith(self.fail[1]):
            raise RuntimeError("%s %s answered HTTP 502" % (method, path))
        if (method, path) == ("POST", "/graphql"):
            assert body["variables"] == {"owner": "o", "name": "r"} and " author{login} bodyHTML " in body["query"], body
            answer = {}
            for alias, commit in re.findall(r'(c[0-9]+):object\(oid:"([0-9a-f]{40})"\)', body["query"]):
                subject = git(self.root, "log", "-1", "--format=%s", commit)
                nodes = []
                for number, pull in sorted(self.pulls.items()):
                    if subject.endswith("(#%d)" % number) or pull.get("subject") == subject:
                        merged = pull.get("merged", True)
                        closes = [{"number": n, "repository": {"nameWithOwner": REPO}} if isinstance(n, int) else
                                  {"number": n[1], "repository": {"nameWithOwner": n[0]}}
                                  for n in pull.get("closes", ())]
                        nodes.append({"number": number, "merged": merged, "bodyHTML": self.render(pull.get("body")),
                                      "mergedAt": "2026-12-01T10:00:00Z" if merged else None,
                                      "lastEditedAt": pull.get("edited"),
                                      "author": {"login": pull["author"]} if "author" in pull else None,
                                      "authorAssociation": pull.get("association", "CONTRIBUTOR"),
                                      "mergeCommit": {"oid": pull.get("merge_commit", commit)} if merged else None,
                                      "closingIssuesReferences": {"nodes": closes}})
                answer[alias] = {"associatedPullRequests": {"totalCount": len(nodes) + self.unlisted,
                                                            "nodes": nodes}}
            return {"data": {"repository": answer}}
        if (method, path) == ("POST", "/markdown"):
            assert body == {"text": body["text"], "mode": "gfm", "context": REPO}, body
            return self.render(body["text"])
        number, comments = re.fullmatch(r"/repos/o/r/issues/([0-9]+)(/comments(?:\?per_page=100&page=1)?)?",
                                        path).groups()
        issue = self.issues.get(int(number))
        if method == "GET" and comments:
            return list(issue["comments"])
        if method == "GET":
            if issue is None:
                return None
            return {"number": int(number), "state": issue.get("state", "open"),
                    "state_reason": issue.get("state_reason"),
                    **({"pull_request": {}} if issue.get("pull_request") else {})}
        self.writes.append((method, int(number), body))
        if method == "POST" and comments:
            issue.setdefault("comments", []).append(
                {"body": body["body"], "user": {"login": "github-actions[bot]"}, "author_association": "NONE"})
        elif method == "PATCH" and not comments:
            assert body == {"state": "closed", "state_reason": "completed"}, body
            issue.update(body)
        else:
            raise AssertionError((method, path))
        return {}


def issue(state="open", **more):
    return {"state": state, "comments": [], **more}


class Repository(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        git(self.root, "init", "--quiet", "-b", "main")

    def commit(self, subject, body=""):
        git(self.root, "commit", "--quiet", "--allow-empty", "-m", subject + ("\n\n" + body if body else ""))
        return git(self.root, "rev-parse", "HEAD")

    def tag(self, name, annotated=False):
        git(self.root, "tag", *(("-a", "-m", name) if annotated else ()), name)

    def switch(self, branch, start=None):
        git(self.root, "switch", "--quiet", *(("-c", branch, start) if start else (branch,)))

    def run_for(self, tag, api, *flags):
        out, err = io.StringIO(), io.StringIO()
        with mock.patch.dict(os.environ, {"GITHUB_REPOSITORY": REPO}), contextlib.redirect_stdout(out), \
                contextlib.redirect_stderr(err):
            code = ric.main([tag, *flags], api=api, root=self.root)
        return code, out.getvalue(), err.getvalue()

    def pulls_of(self, tag):
        """The "(#n)" of the commits of `tag` that its previous release does not hold."""
        messages = ric.commits(tag, ric.previous_tag(tag, self.root), self.root).values()
        return sorted(int(number) for message in messages
                      for number in re.findall(r"\(#([0-9]+)\)$", message.split("\n")[0]))


class PreviousReleaseTests(Repository):
    """main: v0.13.0, two candidates and v0.14.0; release/v0.14 cut there, v0.14.1 and one more fix on it; the line
    merged into main with a merge commit; v0.14.2 on the line after that merge; v0.15.0 on main."""

    def setUp(self):
        super().setUp()
        self.commit("feat: first (#1)")
        self.tag("v0.13.0")
        self.switch("side", "main")
        self.commit("fix: on a branch the next release never held (#90)")
        self.tag("v0.13.1")  # stable and newer, and not an ancestor of anything below
        self.switch("main")
        self.commit("fix: a (#2)")
        self.tag("v0.14.0-rc.1")
        self.commit("fix: b (#3)")
        self.tag("v0.14.0-rc.2", annotated=True)
        self.commit("chore(release): prepare v0.14.0 (#4)")
        self.tag("v0.14.0", annotated=True)
        self.switch("release/v0.14", "main")
        self.commit("fix: c (#5)")
        self.tag("v0.14.1")
        self.commit("fix: d (#8)")
        self.switch("main")
        self.commit("feat: e (#6)")
        git(self.root, "merge", "--quiet", "--no-ff", "-m", "chore: merge release/v0.14 into main", "release/v0.14")
        self.switch("release/v0.14")
        self.commit("chore(release): prepare v0.14.2 (#9)")
        self.tag("v0.14.2")
        self.switch("main")
        self.commit("chore(release): prepare v0.15.0 (#10)")
        self.tag("v0.15.0")

    def test_a_candidate_follows_the_candidate_before_it(self):
        self.assertEqual(ric.previous_tag("v0.14.0-rc.2", self.root), "v0.14.0-rc.1")
        self.assertEqual(self.pulls_of("v0.14.0-rc.2"), [3])

    def test_the_first_candidate_follows_the_newest_stable_ancestor(self):
        self.assertEqual(ric.previous_tag("v0.14.0-rc.1", self.root), "v0.13.0")  # never v0.13.1
        self.assertEqual(self.pulls_of("v0.14.0-rc.1"), [2])

    def test_a_final_follows_the_last_final_and_names_its_candidates_fixes(self):
        self.assertEqual(ric.previous_tag("v0.14.0", self.root), "v0.13.0")
        self.assertEqual(self.pulls_of("v0.14.0"), [2, 3, 4])
        self.assertEqual(ric.previous_tag("v0.14.2", self.root), "v0.14.1")
        self.assertEqual(self.pulls_of("v0.14.2"), [8, 9])

    def test_the_first_release_has_no_previous_one(self):
        self.assertIsNone(ric.previous_tag("v0.13.0", self.root))
        self.assertEqual(self.pulls_of("v0.13.0"), [1])

    def test_a_fix_that_came_through_a_merge_commit_is_found(self):
        # v0.14.1 is an ancestor of v0.15.0 through the merge, v0.14.2 is not. #8 is not on main's first-parent
        # chain: `git log --first-parent` would miss it. #5 shipped in v0.14.1 and is not in the range.
        self.assertEqual(ric.previous_tag("v0.15.0", self.root), "v0.14.1")
        self.assertEqual(self.pulls_of("v0.15.0"), [6, 8, 10])

    def test_a_forward_merged_fix_is_not_announced_twice(self):
        api = FakeGitHub(self.root, {8: {"closes": [100]}, 6: {"closes": [101]}, 9: {}, 10: {"body": "Closes #100"}},
                         {100: issue(), 101: issue()})
        self.assertEqual(self.run_for("v0.14.2", api)[0], 0)
        self.assertEqual([(method, number) for method, number, _ in api.writes], [("POST", 100), ("PATCH", 100)])
        first = len(api.writes)
        code, out, _ = self.run_for("v0.15.0", api)
        self.assertEqual(code, 0)
        # #8 was announced on #100 by v0.14.2: only #10 is new there. #101 is fixed by #6, new in v0.15.0.
        bodies = {number: body["body"] for method, number, body in api.writes[first:] if method == "POST"}
        self.assertEqual(sorted(bodies), [100, 101])
        self.assertIn("Fixed in release [v0.15.0](https://github.com/o/r/releases/tag/v0.15.0): #10.", bodies[100])
        self.assertNotIn("#8", bodies[100])
        # With nothing new, nothing is said: the same range without #10's reference.
        again = FakeGitHub(self.root, {8: {"closes": [100]}, 6: {}, 9: {}, 10: {}}, {100: issue("closed", comments=[
            {"body": "<!-- release-issue-comment: v0.14.2 #8 -->", "user": {"login": "github-actions[bot]"}}])})
        code, out, _ = self.run_for("v0.15.0", again)
        self.assertEqual((code, again.writes), (0, []))
        self.assertIn("#100: an earlier stable release announced #8, nothing to do", out)


class CommentTests(Repository):
    """release/v0.14 after v0.14.0: five pull requests and a direct commit, v0.14.1-rc.1, one more fix, v0.14.1."""

    def setUp(self):
        super().setUp()
        self.commit("chore(release): prepare v0.14.0 (#1)")
        self.tag("v0.14.0")
        self.commit("fix: closed by the pull request's link (#11)")
        self.commit("fix: closed by the commit message (#12)", "Closes #102")
        self.commit("fix: a part of two issues (#13)")
        self.commit("fix: an issue of another repository (#14)", "Fixes other/repo#106")
        self.commit("docs: names no issue (#15)")
        self.direct = self.commit("chore: pushed without a pull request", "Closes #108")
        self.misnamed = self.commit("fix: the subject names an issue (#110)", "Closes #111")
        self.tag("v0.14.1-rc.1")
        self.commit("fix: after the candidate (#16)", "Fixes: https://github.com/o/r/issues/109")
        self.tag("v0.14.1")
        self.pulls = {
            11: {"closes": [101, ("other/repo", 107)]},
            12: {"body": "No keyword here."},
            # #12 is a pull request, #105 an issue of another repository, #999 does not exist: GitHub renders none
            # of them as the link of an issue of this repository. Its closing references are still checked.
            13: {"body": "Refs #103, #104 and other/repo#105\n\nPart of #12. Refs #999. It did not prefix #101.",
                 "closes": [12, 999]},
            14: {}, 15: {"body": None}, 16: {},
        }
        self.issues = {number: issue() for number in (101, 102, 103, 104, 105, 106, 107, 108, 109, 110, 111)}
        self.issues[12] = issue(pull_request=True)
        self.issues[104]["state"] = "closed"
        self.api = FakeGitHub(self.root, self.pulls, self.issues)

    def bodies(self, number):
        return [comment["body"] for comment in self.issues[number]["comments"]]

    def test_a_candidate_comments_and_closes_nothing(self):
        code, out, _ = self.run_for("v0.14.1-rc.1", self.api)
        self.assertEqual(code, 0)
        self.assertEqual([(method, number) for method, number, _ in self.api.writes],
                         [("POST", 101), ("POST", 102), ("POST", 103), ("POST", 104)])
        link = "[v0.14.1-rc.1](https://github.com/o/r/releases/tag/v0.14.1-rc.1)"
        self.assertEqual(self.bodies(101), ["The fix for this issue is in release candidate %s: #11.\n\n"
                                            "<!-- release-issue-comment: v0.14.1-rc.1 #11 -->" % link])
        self.assertEqual(self.bodies(102)[0].split("\n")[0],
                         "The fix for this issue is in release candidate %s: #12." % link)
        self.assertEqual(self.bodies(103)[0].split("\n")[0],
                         "A part of the fix for this issue is in release candidate %s: #13." % link)
        self.assertEqual({number: self.issues[number]["state"] for number in (101, 102, 103, 104)},
                         {101: "open", 102: "open", 103: "open", 104: "closed"})
        self.assertIn("v0.14.1-rc.1 (release candidate), after v0.14.0: 5 pull requests, 6 issues named", out)

    def test_a_stable_release_closes_what_is_fixed_and_leaves_what_is_partly_fixed(self):
        self.assertEqual(self.run_for("v0.14.1-rc.1", self.api)[0], 0)
        before = len(self.api.writes)
        self.assertEqual(self.run_for("v0.14.1", self.api)[0], 0)
        # A closing reference closes at the stable release; "Refs" and "Part of" only comment; the issue that was
        # closed already (#104) is commented and left closed.
        self.assertEqual([(method, number) for method, number, _ in self.api.writes[before:]],
                         [("POST", 101), ("PATCH", 101), ("POST", 102), ("PATCH", 102), ("POST", 103),
                          ("POST", 104), ("POST", 109), ("PATCH", 109)])
        link = "[v0.14.1](https://github.com/o/r/releases/tag/v0.14.1)"
        self.assertEqual(self.bodies(101)[1], "Fixed in release %s: #11.\n\n"
                                              "<!-- release-issue-comment: v0.14.1 #11 -->" % link)
        self.assertEqual(self.bodies(103)[1], "Partly fixed in release %s: #13.\n\n"
                                              "<!-- release-issue-comment: v0.14.1 #13 -->" % link)
        self.assertEqual(self.bodies(109), ["Fixed in release %s: #16.\n\n"
                                            "<!-- release-issue-comment: v0.14.1 #16 -->" % link])
        states = {number: self.issues[number]["state"] for number in self.issues}
        self.assertEqual({number for number, state in states.items() if state == "closed"}, {101, 102, 104, 109})
        # One comment per issue and release: the candidate's and the final's.
        self.assertEqual({number: len(self.bodies(number)) for number in (101, 102, 103, 104)},
                         {101: 2, 102: 2, 103: 2, 104: 2})

    def test_a_pull_request_another_repository_and_a_commit_without_pull_request_are_never_touched(self):
        self.assertEqual(self.run_for("v0.14.1", self.api)[0], 0)
        touched = {number for _, number, _ in self.api.writes}
        self.assertEqual(touched, {101, 102, 103, 104, 109})
        # #12 is a pull request, and so is every "(#n)" of a subject; #105, #106 and #107 are
        # issues of another repository; #108 is named by a commit that has no pull request; #110 is an issue named
        # as if it were a pull request: GitHub knows no pull request of that commit, so its "Closes #111" is not
        # read; #999 is nothing.
        for number in (11, 12, 13, 14, 15, 16, 105, 106, 107, 108, 110, 111, 999):
            self.assertNotIn(number, touched)
        _, out, _ = self.run_for("v0.14.1", FakeGitHub(self.root, self.pulls, self.issues), "--dry-run")
        self.assertIn("#12: a pull request, skipped", out)
        self.assertIn("#999: no such issue, skipped", out)

    def test_the_pull_request_of_a_commit_is_asked_from_github_and_not_read_from_its_subject(self):
        # A squash commit whose subject lost its "(#n)" is still the merge commit of its pull request. A subject
        # that names an open pull request, or one that was merged as another commit, makes no body count; nor
        # does an open pull request that holds a merged commit (GitHub lists it with that commit).
        unnumbered = "feat: squashed without a number at the end"
        self.commit(unnumbered)
        opened = self.commit("fix: the subject names an open pull request (#18)")
        elsewhere = self.commit("fix: the subject names a pull request merged as another commit (#19)")
        self.tag("v0.14.2")
        self.pulls.update({17: {"subject": unnumbered, "closes": [120]},
                           18: {"merged": False, "body": "Closes #121"},
                           19: {"merge_commit": "0" * 40, "body": "Closes #122"},
                           20: {"subject": unnumbered, "merged": False, "body": "Closes #123"}})
        self.issues.update({number: issue() for number in (120, 121, 122, 123)})
        code, out, _ = self.run_for("v0.14.2", self.api)
        self.assertEqual(code, 0)
        self.assertEqual([(method, number) for method, number, _ in self.api.writes], [("POST", 120), ("PATCH", 120)])
        self.assertEqual(out.splitlines(), [
            "v0.14.2 (stable release), after v0.14.1: 1 pull requests, 1 issues named",
            "commit %s: no merged pull request, not read" % elsewhere[:12],
            "commit %s: no merged pull request, not read" % opened[:12],
            "#120 (open): fixed by #17: comment and close"])
        # GitHub answers a part of the pull requests of a commit and the merged one is not in it: a failed read.
        api = FakeGitHub(self.root, self.pulls, self.issues)
        api.unlisted = 1
        code, _, err = self.run_for("v0.14.2", api)
        self.assertEqual((code, api.writes), (1, []))
        self.assertIn("commit %s is in more pull requests than were read" % elsewhere[:12], err)

    def test_a_pull_request_edited_after_its_merge_is_read_only_from_a_maintainer(self):
        # After the candidate, the author of #11 writes two closing keywords into its body, and GitHub takes one
        # as a closing reference: neither counts, and the reference GitHub had before (#101) goes with them. The
        # commit message of #12 still counts. An edit before the merge, and a maintainer's edit after it, count.
        self.assertEqual(self.run_for("v0.14.1-rc.1", self.api)[0], 0)
        self.pulls[11].update(body="Closes #105\n\nFixes #106", closes=[101, 105], edited="2026-12-01T10:00:01Z",
                              author="ordinary", association="MEMBER")
        self.pulls[12].update(body="Closes #107", edited="2026-12-02T00:00:00Z")
        self.pulls[14].update(body="Closes #108", edited="2026-12-01T09:59:59Z", author="NONE")
        self.pulls[15].update(body="Closes #110", edited="2026-12-03T00:00:00Z", author=ric.release_policy.MAINTAINERS[0])
        before = len(self.api.writes)
        code, out, _ = self.run_for("v0.14.1", self.api)
        self.assertEqual(code, 0)
        self.assertEqual({number for method, number, _ in self.api.writes[before:] if method == "PATCH"},
                         {102, 108, 109, 110})
        for number in (11, 12):
            self.assertIn("#%d: edited after its merge by an author who is no maintainer; only its commit message "
                          "is read\n" % number, out)
        self.assertEqual(out.count("edited after its merge"), 2)
        self.assertEqual({number: self.issues[number]["state"] for number in (101, 105, 106, 107)},
                         {101: "open", 105: "open", 106: "open", 107: "open"})
        self.assertEqual(len(self.bodies(101)), 1)  # the candidate's comment, and none of the stable release

    def test_a_reopened_issue_is_commented_and_not_closed_again(self):
        # A merge into main closed #101 and its reporter reopened it, because the candidate still failed: the
        # stable release comments and leaves it open, and says so.
        self.issues[101]["state_reason"] = "reopened"
        code, out, _ = self.run_for("v0.14.1", self.api)
        self.assertEqual(code, 0)
        self.assertEqual([(method, number) for method, number, _ in self.api.writes if number in (101, 102)],
                         [("POST", 101), ("POST", 102), ("PATCH", 102)])
        self.assertIn("#101 (open): fixed by #11: comment; it was reopened and stays open", out)
        self.assertEqual((self.issues[101]["state"], self.issues[102]["state"]), ("open", "closed"))
        # #102 was closed by that run and is reopened after it: a second run for the release leaves it open.
        self.assertEqual(self.issues[102]["state_reason"], "completed")
        self.issues[102].update(state="open", state_reason="reopened")
        done = list(self.api.writes)
        code, out, _ = self.run_for("v0.14.1", self.api)
        self.assertEqual((code, self.api.writes), (0, done))
        self.assertIn("#102 (open): fixed by #12: already commented, nothing to do; it was reopened and stays open",
                      out)
        # A candidate closes nothing and says nothing about it; an issue that is only partly fixed neither.
        self.issues[103]["state_reason"] = "reopened"
        _, out, _ = self.run_for("v0.14.1", self.api, "--dry-run")
        self.assertIn("#103 (open): partly fixed by #13: already commented, nothing to do\n", out)
        _, out, _ = self.run_for("v0.14.1-rc.1", FakeGitHub(self.root, self.pulls, self.issues), "--dry-run")
        self.assertIn("#101 (open): fixed by #11: comment\n", out)

    def test_a_second_run_writes_nothing(self):
        for tag in ("v0.14.1-rc.1", "v0.14.1"):
            self.assertEqual(self.run_for(tag, self.api)[0], 0)
            done = list(self.api.writes)
            code, out, _ = self.run_for(tag, self.api)
            self.assertEqual((code, self.api.writes), (0, done))
            self.assertIn("already commented, nothing to do", out)

    def test_a_marker_written_by_anybody_else_does_not_count(self):
        marker = "<!-- release-issue-comment: v0.14.1 #11 -->"
        self.issues[101]["comments"].append({"body": marker, "user": {"login": "x"}, "author_association": "NONE"})
        self.issues[101]["comments"].append({"body": marker, "user": {"login": "y"}, "author_association": "MEMBER"})
        self.issues[102]["comments"].append({"body": marker, "user": {"login": ric.release_policy.MAINTAINERS[0]}})
        self.assertEqual(self.run_for("v0.14.1", self.api)[0], 0)
        writes = [(method, number) for method, number, _ in self.api.writes if number in (101, 102)]
        # #102 carries a maintainer's comment for this release (a run by hand): not commented again, still closed.
        self.assertEqual(writes, [("POST", 101), ("PATCH", 101), ("PATCH", 102)])

    def test_a_dry_run_prints_the_plan_and_writes_nothing(self):
        code, out, _ = self.run_for("v0.14.1", self.api, "--dry-run")
        self.assertEqual((code, self.api.writes), (0, []))
        self.assertEqual(out.splitlines(), [
            "v0.14.1 (stable release), after v0.14.0: 6 pull requests, 7 issues named",
            "commit %s: no merged pull request, not read" % self.misnamed[:12],
            "commit %s: no merged pull request, not read" % self.direct[:12],
            "#12: a pull request, skipped",
            "#101 (open): fixed by #11: comment and close",
            "#102 (open): fixed by #12: comment and close",
            "#103 (open): partly fixed by #13: comment",
            "#104 (closed): partly fixed by #13: comment",
            "#109 (open): fixed by #16: comment and close",
            "#999: no such issue, skipped",
            "dry run: nothing was written"])

    def test_a_failed_read_ends_non_zero_before_anything_is_written(self):
        for fail in (("POST", "/graphql"), ("POST", "/markdown"), ("GET", "/issues/109"),
                     ("GET", "/issues/103/comments?per_page=100&page=1")):
            with self.subTest(fail=fail):
                api = FakeGitHub(self.root, self.pulls, self.issues, fail)
                code, _, err = self.run_for("v0.14.1", api)
                self.assertEqual((code, api.writes), (1, []))  # #101 and #102 come first and are not touched
                self.assertIn("::error::release issue comments: RuntimeError", err)
        # An answer with errors beside its data, or without the repository, is a failed read too.
        for broken in ({"errors": [{"type": "FORBIDDEN"}]}, {"data": {"repository": None}}):
            api = FakeGitHub(self.root, self.pulls, self.issues)

            def partly(method, path, body=None, api=api, broken=broken):
                answer = api(method, path, body)
                return {**answer, **broken} if path == "/graphql" else answer
            self.assertEqual((self.run_for("v0.14.1", partly)[0], api.writes), (1, []), broken)

    def test_a_failed_write_never_leaves_an_issue_closed_without_its_comment(self):
        api = FakeGitHub(self.root, self.pulls, self.issues, ("POST", "/issues/102/comments"))
        self.assertEqual(self.run_for("v0.14.1", api)[0], 1)
        # #101 is done, #102 is neither commented nor closed, and nothing after it is touched.
        self.assertEqual([(method, number) for method, number, _ in api.writes], [("POST", 101), ("PATCH", 101)])
        self.assertEqual((self.issues[102]["state"], self.bodies(102)), ("open", []))
        # The close fails after the comment: the next run closes it and comments nothing twice.
        api = FakeGitHub(self.root, self.pulls, self.issues, ("PATCH", "/issues/102"))
        self.assertEqual(self.run_for("v0.14.1", api)[0], 1)
        self.assertEqual([(method, number) for method, number, _ in api.writes], [("POST", 102)])
        api = FakeGitHub(self.root, self.pulls, self.issues)
        self.assertEqual(self.run_for("v0.14.1", api)[0], 0)
        self.assertEqual([(method, number) for method, number, _ in api.writes],
                         [("PATCH", 102), ("POST", 103), ("POST", 104), ("POST", 109), ("PATCH", 109)])
        self.assertEqual([len(self.bodies(number)) for number in (101, 102, 103, 104, 109)], [1, 1, 1, 1, 1])

    def test_anything_but_a_release_tag_fails_closed_without_a_call(self):
        api = mock.Mock()
        for tag in ("main", "v0.14", "v0.14.1+build", "v0.14.1 --dry-run", "proxcloud-sandbox-v0.2.2", ""):
            code, _, err = self.run_for(tag, api)
            self.assertEqual(code, 1)
            self.assertNotIn(tag or "\0", err)
        api.assert_not_called()


class RenderedTests(Repository):
    def test_code_and_the_text_of_a_link_close_nothing_at_a_stable_release(self):
        # One pull request for each text that names #592 in code or in the text of a link, the text in its
        # description and in its commit message. The fixture was rendered for another repository.
        shapes = RENDERED["not_read"]
        self.commit("chore(release): prepare v0.14.0 (#1)")
        self.tag("v0.14.0")
        for number, shape in enumerate(shapes, 21):
            self.commit("fix: one text (#%d)" % number, shape["text"])
        self.tag("v0.14.1")
        theirs, ours = "https://github.com/%s/" % RENDERED["repository"], "https://github.com/%s/" % REPO
        api = FakeGitHub(self.root, {number: {"body": shape["text"]} for number, shape in enumerate(shapes, 21)},
                         {592: issue(), 593: issue(), 594: issue()},
                         rendered={shape["text"]: shape["html"].replace(theirs, ours) for shape in shapes})
        code, out, _ = self.run_for("v0.14.1", api)
        self.assertEqual(code, 0)
        self.assertIn("v0.14.1 (stable release), after v0.14.0: 30 pull requests, 2 issues named\n", out)
        self.assertEqual([(method, number) for method, number, _ in api.writes],
                         [("POST", 593), ("PATCH", 593), ("POST", 594)])
        self.assertEqual(api.issues[592], issue())


class ReferenceTests(unittest.TestCase):
    def test_a_text_is_read_as_github_rendered_it(self):
        # Closing keywords with one reference each, "Refs" with a list, and no number that GitHub shows as code, as
        # the text of a link, as a pull request or as plain text: see the names of the fixture.
        self.assertEqual((len(RENDERED["read"]), len(RENDERED["not_read"])), (10, 30))
        for entry in RENDERED["read"] + RENDERED["not_read"]:
            with self.subTest(entry["name"]):
                self.assertEqual(ric.references(entry["html"], RENDERED["repository"]),
                                 (set(entry["closing"]), set(entry["partly"])))
        self.assertEqual(ric.references(None, REPO), (set(), set()))

    def test_a_link_counts_only_where_github_writes_one(self):
        def link(number, path="o/r/issues"):
            return '<a class="issue-link js-issue-link" href="https://github.com/%s/%d">#%d</a>' % (
                path, number, number)
        for name, rendered, expected in (
                ("the repository in other letters", "<p>Closes %s</p>" % link(1, "O/R/issues"), ({1}, set())),
                ("another repository, a pull request, a comment of an issue",
                 "<p>Closes %s closes %s closes %s</p>" % (
                     link(1, "xo/r/issues"), link(2, "o/r/pull"), link(3).replace('3"', '3#issuecomment-1"')),
                 (set(), set())),
                ("a keyword earlier in the sentence, and one inside a word",
                 "<p>Fixes the build and names %s, refs to %s, the href %s</p>" % (link(1), link(2), link(3)),
                 (set(), set())),
                ("in code", "<p><code>Closes %s</code></p>" % link(1), (set(), set())),
                ("in a block of code", "<pre>Closes %s</pre>" % link(1), (set(), set())),
                ("in another link", '<p><a href="https://example.invalid">Closes %s</a></p>' % link(1), (set(), set())),
                ("after code, a block and a link, text is read again",
                 '<p><code>x</code> Closes %s</p><pre>y</pre><p>Refs %s <a href="https://example.invalid">z</a> '
                 'fixes %s'
                 % (link(1), link(2), link(3)), ({1, 3}, {2})),
                ("a tag ends a list", "<p>Refs %s<br>, %s and %s</p>" % (link(1), link(2), link(3)), (set(), {1})),
                ("a pull request has its place in a list", "<p>Refs %s, %s</p>" % (link(1, "o/r/pull"), link(2)),
                 (set(), {2})),
        ):
            self.assertEqual(ric.references(rendered, REPO), expected, name)

    def test_releases_sort_by_version_with_a_candidate_before_its_final(self):
        tags = ["v0.14.0", "v0.9.0", "v0.14.0-rc.2", "v0.14.0-rc.10", "v0.14.1-rc.1", "v0.13.12"]
        self.assertEqual(sorted(tags, key=ric.order),
                         ["v0.9.0", "v0.13.12", "v0.14.0-rc.2", "v0.14.0-rc.10", "v0.14.0", "v0.14.1-rc.1"])


class GitHubCallTests(unittest.TestCase):
    def test_the_renderer_answers_html_and_every_other_call_json(self):
        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_POST(self):
                asked = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                answer = ("<p>%s</p>" % asked["text"] if self.path == "/markdown" else '{"data": 1}').encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Length", str(len(answer)))
                self.end_headers()
                self.wfile.write(answer)
        server = http.server.HTTPServer(("127.0.0.1", 0), Handler)
        self.addCleanup(server.server_close)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.shutdown)
        with mock.patch.dict(os.environ, {"GITHUB_API_URL": "http://127.0.0.1:%d" % server.server_port,
                                          "GH_TOKEN": "t"}), mock.patch.object(ric.time, "sleep") as sleep:
            self.assertEqual(ric.github("POST", "/markdown", {"text": "Closes #1 \u2013 {"}),
                             "<p>Closes #1 \u2013 {</p>")
            self.assertEqual(sleep.call_count, 1)  # a rendering waits like a write
            self.assertEqual(ric.github("POST", "/graphql", {}), {"data": 1})
            self.assertEqual(sleep.call_count, 1)


if __name__ == "__main__":
    unittest.main(verbosity=2)
