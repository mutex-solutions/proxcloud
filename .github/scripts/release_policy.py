#!/usr/bin/env python3
"""Validate app release tags and emit strict GitHub step outputs (stdlib only).

App images use the tag verbatim, so only stable vX.Y.Z and vX.Y.Z-rc.N
are release tags here. In particular, SemVer build metadata is not a Docker tag.
No input is stripped, evaluated as shell text, or used before full validation.

  release_policy.py          the outputs tag, version and flags for GITHUB_REF_NAME
  release_policy.py nightly  exit 1 unless the newest completed nightly run of test.yml on main (event schedule, or
                             workflow_dispatch: started by hand) is green on its first attempt, or a triage verdict
                             names it: a comment on an issue or a pull request by an owner, member or collaborator
                             with a line `triage-verdict: <run id> <why the tag may go on>` (docs/ci-release.md, "The
                             nightly run"). A run started by hand on another branch never counts. Reads the GitHub API with GH_TOKEN (actions, issues and pull requests: read).
"""
import json
import os
import re
import sys
import urllib.parse
import urllib.request


_NUMBER = r"(?:0|[1-9][0-9]*)"
_TAG = re.compile(rf"v{_NUMBER}\.{_NUMBER}\.{_NUMBER}(?:-rc\.{_NUMBER})?")


def release_policy(tag):
    """Return the exact version and gh flags, or fail closed on an invalid tag."""
    if not isinstance(tag, str) or not _TAG.fullmatch(tag):
        raise ValueError("app release tag must be vX.Y.Z or vX.Y.Z-rc.N, without leading zeroes")
    prerelease = "-rc." in tag
    return {"tag": tag, "version": tag[1:],
            "flags": ["--prerelease", "--latest=false"] if prerelease else ["--latest"]}


NIGHTLY_EVENTS = ("schedule", "workflow_dispatch")
NIGHTLY_RUNS = "/repos/{repo}/actions/workflows/test.yml/runs?branch=main&event={event}&status=completed&per_page=1"
_VERDICT = re.compile(r"(?m)^[ \t]*triage-verdict:[ \t]*([0-9]+)[ \t]+\S")
_TRUSTED = ("OWNER", "MEMBER", "COLLABORATOR")


def nightly_verdict(run, comments):
    """None when a tag may go on after the nightly run `run` (a run of the REST API, None when none completed),
    else why not. A green run counts only on its first attempt: a rerun that turned it green is not a verdict."""
    if run is None:
        return ("no nightly run of test.yml on main has completed yet: start one with 'gh workflow run test.yml "
                "--ref main', or wait for the scheduled one (19:41 UTC, which GitHub may start late or skip)")
    if run.get("conclusion") == "success" and run.get("run_attempt") == 1:
        return None
    for comment in comments:
        user = comment.get("user") or {}
        if (user.get("type") != "Bot" and comment.get("author_association") in _TRUSTED
                and str(run.get("id")) in _VERDICT.findall(comment.get("body") or "")):
            return None
    return ("the newest nightly run %s is %s (attempt %s) and no triage verdict names it: write a comment with the "
            "line 'triage-verdict: %s <what it was and why the tag may go on>'"
            % (run.get("html_url"), run.get("conclusion"), run.get("run_attempt"), run.get("id")))


def check_nightly(repo, get):
    """nightly_verdict for the newest nightly run, with get(path) -> the decoded JSON of a GitHub API GET: the newer
    by created_at of the newest completed scheduled run and the newest completed run started by hand, both on main."""
    runs = [run for event in NIGHTLY_EVENTS
            for run in get(NIGHTLY_RUNS.format(repo=repo, event=event))["workflow_runs"]
            if run.get("event") == event and run.get("head_branch") == "main"]  # the query's filters, checked again
    run = max(runs, key=lambda run: run["created_at"], default=None)
    comments = []
    if run is not None and not (run.get("conclusion") == "success" and run.get("run_attempt") == 1):
        since = urllib.parse.quote(run["created_at"])
        for page in range(1, 51):
            batch = get("/repos/%s/issues/comments?since=%s&per_page=100&page=%d" % (repo, since, page))
            comments += batch
            if len(batch) < 100:
                break
        else:
            raise ValueError("more than 5000 comments since the nightly run: read them by hand")
    return nightly_verdict(run, comments)


def github_get(path):
    request = urllib.request.Request(os.environ.get("GITHUB_API_URL", "https://api.github.com") + path, headers={
        "Accept": "application/vnd.github+json", "X-GitHub-Api-Version": "2022-11-28",
        "Authorization": "Bearer " + os.environ["GH_TOKEN"]})
    with urllib.request.urlopen(request, timeout=30) as response:
        return json.load(response)


def main():
    if sys.argv[1:] == ["nightly"]:
        try:
            why = check_nightly(os.environ["GITHUB_REPOSITORY"], github_get)
        except Exception as error:  # fail closed: a tag never goes on because the check could not run
            print("::error::the nightly run could not be read (%s)" % type(error).__name__, file=sys.stderr)
            return 1
        if why:
            print("::error::%s" % why, file=sys.stderr)
            return 1
        print("the newest nightly run is green, or a triage verdict names it")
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
