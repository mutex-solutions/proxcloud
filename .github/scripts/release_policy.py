#!/usr/bin/env python3
"""Validate app release tags and emit strict GitHub step outputs (stdlib only).

App images use the tag verbatim, so only stable vX.Y.Z and vX.Y.Z-rc.N
are release tags here. In particular, SemVer build metadata is not a Docker tag.
No input is stripped, evaluated as shell text, or used before full validation.

A release is tagged on its release line: vX.Y.Z and vX.Y.Z-rc.N on the branch release/vX.Y.

  release_policy.py          the outputs tag, version and flags for GITHUB_REF_NAME
  release_policy.py line     exit 1 unless the checked-out commit is on origin/release/vX.Y of the tag
                             GITHUB_REF_NAME and the BOM's `release:` is the tag's version. Needs the full history
                             and origin's branches (fetch-depth: 0).
  release_policy.py nightly  exit 1 unless every nightly run of test.yml it judges is green on its first attempt,
                             or a triage verdict names it: a comment on an issue or a pull request by an owner,
                             member or collaborator with a line `triage-verdict: <run id> <why the tag may go on>`.
                             It judges the completed runs started by hand (workflow_dispatch) on the release line
                             of the tag GITHUB_REF_NAME whose head is the checked-out commit, and exits 1 when
                             there is none. No other run clears a red one, and a run of another branch (main
                             included) or of another commit never counts. Reads the GitHub API with GH_TOKEN
                             (actions, issues and pull requests: read).
  release_policy.py base     exit 1 when a pull request into a release line (BASE_REF release/*, BASE_SHA,
                             HEAD_SHA) holds commits of main the line lacks: every merge base of its head with
                             origin/main must be on the line. Any other event passes.
"""
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import urllib.parse
import urllib.request

sys.path.insert(0, str(Path(__file__).resolve().parent))
import bom_verify  # noqa: E402

ROOT = Path(__file__).resolve().parents[2]
BOM = "deploy/platform/platform-bom.yaml"
_NUMBER = r"(?:0|[1-9][0-9]*)"
_TAG = re.compile(rf"v{_NUMBER}\.{_NUMBER}\.{_NUMBER}(?:-rc\.{_NUMBER})?")
_SHA = re.compile(r"[0-9a-f]{40}")


def release_policy(tag):
    """Return the exact version and gh flags, or fail closed on an invalid tag."""
    if not isinstance(tag, str) or not _TAG.fullmatch(tag):
        raise ValueError("app release tag must be vX.Y.Z or vX.Y.Z-rc.N, without leading zeroes")
    prerelease = "-rc." in tag
    return {"tag": tag, "version": tag[1:],
            "flags": ["--prerelease", "--latest=false"] if prerelease else ["--latest"]}


def release_line(tag):
    """release/vX.Y, the branch every tag of the minor X.Y sits on; fails closed on an invalid tag."""
    return "release/v" + ".".join(release_policy(tag)["version"].split(".")[:2])


def _git(root, *args):
    return subprocess.run(("git",) + args, cwd=root, capture_output=True, text=True)


def head_commit(root=ROOT):
    return _git(root, "rev-parse", "--verify", "HEAD^{commit}").stdout.strip()


def check_line(tag, root=ROOT):
    """None when the tag may publish from the commit checked out in `root`, else why not."""
    line = release_line(tag)
    if _git(root, "merge-base", "--is-ancestor", "HEAD", "origin/" + line).returncode != 0:
        return ("the commit of %s is not on origin/%s (or that branch is not fetched): a release is tagged on the "
                "release line of its version, never on main or on another branch" % (tag, line))
    release = bom_verify.parse_bom((Path(root) / BOM).read_text(encoding="utf-8"))[0]
    if release != tag[1:]:
        return "the BOM of the tagged commit is release %s, and the tag %s needs %s" % (release, tag, tag[1:])
    return None


def check_base(base_ref, base, head, root=ROOT):
    """None when a pull request with this base branch, base commit and head commit may be merged, else why not."""
    if not base_ref.startswith("release/"):
        return None
    if not (_SHA.fullmatch(base) and _SHA.fullmatch(head)):
        raise ValueError("base or head commit missing")
    found = _git(root, "merge-base", "--all", head, "origin/main")
    if found.returncode != 0 or not found.stdout.split():
        return "no merge base of the head with origin/main could be computed (the check needs the full history)"
    for commit in found.stdout.split():
        if _git(root, "merge-base", "--is-ancestor", commit, base).returncode != 0:
            # The branch name is not echoed: it is not validated text.
            return ("the head holds commits of main that the release line lacks (commit %s of main is not on the "
                    "line): a branch for a release line is made from the line and never has main merged in. Move "
                    "it with 'git rebase --onto origin/<the line> <its base on main> <the branch>'" % commit[:12])
    return None


LINE_RUNS = ("/repos/{repo}/actions/workflows/test.yml/runs?branch={line}&event=workflow_dispatch&status=completed"
             "&head_sha={sha}&per_page=100")
_VERDICT = re.compile(r"(?m)^[ \t]*triage-verdict:[ \t]*([0-9]+)[ \t]+\S")
_TRUSTED = ("OWNER", "MEMBER", "COLLABORATOR")


def _green(run):
    return run.get("conclusion") == "success" and run.get("run_attempt") == 1


def nightly_verdict(run, comments):
    """None when a tag may go on after the nightly run `run` (a run of the REST API), else why not. A green run
    counts only on its first attempt: a rerun that turned it green is not a verdict."""
    if _green(run):
        return None
    for comment in comments:
        user = comment.get("user") or {}
        if (user.get("type") != "Bot" and comment.get("author_association") in _TRUSTED
                and str(run.get("id")) in _VERDICT.findall(comment.get("body") or "")):
            return None
    return ("the nightly run %s is %s (attempt %s) and no triage verdict names it (a newer run started by hand never "
            "clears it): write a comment with the line 'triage-verdict: %s <what it was and why the tag may go on>'"
            % (run.get("html_url"), run.get("conclusion"), run.get("run_attempt"), run.get("id")))


def check_nightly(repo, get, line, sha):
    """None when a tag on the commit `sha` of the release line `line` may go on, else why not, with get(path) -> the
    decoded JSON of a GitHub API GET. It judges every completed run of test.yml started by hand on the line whose
    head is that commit: at least one, each green on its first attempt or named by a triage verdict."""
    if not _SHA.fullmatch(sha):
        raise ValueError("the tagged commit could not be read")
    answer = get(LINE_RUNS.format(repo=repo, line=urllib.parse.quote(line, safe=""), sha=sha))
    if answer["total_count"] > len(answer["workflow_runs"]):
        return ("%d completed runs of test.yml on %s started by hand to judge, more than one page of the API "
                "(100): judge them by hand" % (answer["total_count"], line))
    runs = [run for run in answer["workflow_runs"]  # the query's filters again
            if run.get("event") == "workflow_dispatch" and run.get("head_branch") == line and run.get("head_sha") == sha]
    if not runs:
        return ("no nightly run of test.yml started by hand on %s has completed at the tagged commit %s (a run of "
                "main or of another commit never counts): start one with 'gh workflow run test.yml --ref %s' while "
                "that commit is the head of the line, and tag after it" % (line, sha, line))
    red = [run for run in runs if not _green(run)]
    comments = []
    if red:
        since = urllib.parse.quote(min(run["created_at"] for run in red))
        for page in range(1, 51):
            batch = get("/repos/%s/issues/comments?since=%s&per_page=100&page=%d" % (repo, since, page))
            comments += batch
            if len(batch) < 100:
                break
        else:
            raise ValueError("more than 5000 comments since the nightly run: read them by hand")
    return "; ".join(why for why in (nightly_verdict(run, comments) for run in red) if why) or None


def github_get(path):
    request = urllib.request.Request(os.environ.get("GITHUB_API_URL", "https://api.github.com") + path, headers={
        "Accept": "application/vnd.github+json", "X-GitHub-Api-Version": "2022-11-28",
        "Authorization": "Bearer " + os.environ["GH_TOKEN"]})
    with urllib.request.urlopen(request, timeout=30) as response:
        return json.load(response)


def _check(mode, env):
    tag = env.get("GITHUB_REF_NAME", "")
    if mode == "line":
        return check_line(tag), "the tag is on its release line and names the BOM's release"
    if mode == "base":
        return (check_base(env.get("BASE_REF", ""), env.get("BASE_SHA", ""), env.get("HEAD_SHA", "")),
                "not a pull request into a release line, or its head holds no commit of main the line lacks")
    return (check_nightly(env["GITHUB_REPOSITORY"], github_get, release_line(tag), head_commit()),
            "every nightly run judged is green on its first attempt, or a triage verdict names it")


def main():
    if sys.argv[1:] in (["line"], ["nightly"], ["base"]):
        try:
            why, passed = _check(sys.argv[1], os.environ)
        except Exception as error:  # fail closed: a tag never goes on because the check could not run
            print("::error::the %s check could not run (%s)" % (sys.argv[1], type(error).__name__), file=sys.stderr)
            return 1
        if why:
            print("::error::%s" % why, file=sys.stderr)
            return 1
        print(passed)
        return 0
    try:
        policy = release_policy(os.environ.get("GITHUB_REF_NAME", ""))
    except ValueError as error:
        # Do not echo untrusted tag contents into workflow commands or logs.
        print("::error::%s" % error, file=sys.stderr)
        return 1
    print("tag=%s" % policy["tag"])
    print("version=%s" % policy["version"])
    # All flags are fixed literals, never substrings supplied by the tag.
    print("flags=%s" % " ".join(policy["flags"]))
    return 0


if __name__ == "__main__":
    sys.exit(main())
