#!/usr/bin/env python3
"""Tell the issues which release holds their fix, and close them at a stable release (stdlib only).

  release_issue_comments.py [--dry-run] [vX.Y.Z | vX.Y.Z-rc.N]

The tag is the argument, else GITHUB_REF_NAME; the repository is GITHUB_REPOSITORY; the token is GH_TOKEN (issues:
write, and only reads with --dry-run). Needs the full history and the tags (fetch-depth: 0). docker.yml runs it in
the job `release-issues`, after the GitHub Release of a tag exists (docs/ci-release.md, "What a release does to
issues").

Which issues: the commits of the tag that the previous release did not hold, merged-in commits included (a fix
reaches main through the merge commit of a release line). The previous release of a candidate vX.Y.Z-rc.N is the
newest earlier candidate of the same X.Y.Z, and for the first one the newest stable release that is an ancestor; of a
stable vX.Y.Z it is the newest stable release that is an ancestor, so a final names its candidates' fixes too. GitHub
is asked for the pull request of each such commit: the merged one whose merge commit it is. A commit that has none is
printed and not read. An issue of this repository is FIXED when the pull request closes it (GitHub's closing
references, or a closing keyword in the pull request body or in the commit message: "Closes #n", "Fixes #n",
"Resolves #n") and PARTLY fixed when one of the two texts says "Refs #n" or "Part of #n". Both texts are read as
GitHub renders them, the commit message through POST /markdown, which writes nothing: a number counts where GitHub
made it the link of an issue and the keyword is the plain text directly before it (_Rendered). The body and GitHub's
references of a pull request that was edited after its merge are read only when its author is an owner, a member or
a collaborator; its commit message always is. A number that is a pull request is never commented.

What it writes: one comment per issue and release, found again by a hidden marker that names the tag and the pull
requests. A candidate only comments. A stable release comments, and closes a FIXED issue that is open, unless
somebody reopened it: it was closed once and a person said the fix does not hold. Pull requests that an earlier
stable release already announced on the issue (a fix of v0.14.1 that reaches v0.15.0 through the forward merge) are
not announced again. Everything is read before anything is written, and an issue is commented before it is closed:
a failed call ends the run with exit 1, and a second run finishes what is left.
"""
import argparse
from html.parser import HTMLParser
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time
import urllib.error
import urllib.request

sys.path.insert(0, str(Path(__file__).resolve().parent))
import release_policy  # noqa: E402

ROOT = release_policy.ROOT
_REPO = re.compile(r"[\w.-]+/[\w.-]+")
# GitHub's closing keywords, one reference each, as GitHub reads them: the text that ends directly before the link.
# "Refs" takes a list, "Refs #1, #2 and #3": _MORE is what stands between two links of it.
_CLOSING = re.compile(r"\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?):?[ \t]+$", re.IGNORECASE)
_PARTLY = re.compile(r"\b(?:refs?|part[ \t]+of):?[ \t]+$", re.IGNORECASE)
_MORE = re.compile(r"(?:,|,?[ \t]+and)?[ \t]*")
_HIDES = ("pre", "code", "a")
_MARKER = re.compile(r"<!-- release-issue-comment: (\S+)((?: #[0-9]+)+) -->")
# Whose marker counts: the workflow's own comments, and those of a person who may run the script by hand.
_TRUSTED = ("OWNER", "MEMBER", "COLLABORATOR")
_QUERY = "query($owner:String!,$name:String!){repository(owner:$owner,name:$name){%s}}"
# The pull requests of one commit. GitHub lists every pull request that holds the commit, open ones too.
_COMMIT = ('c%d:object(oid:"%s"){... on Commit{associatedPullRequests(first:20){totalCount nodes{number merged '
           "mergeCommit{oid} mergedAt lastEditedAt authorAssociation bodyHTML "
           "closingIssuesReferences(first:100){nodes{number repository{nameWithOwner}}}}}}}")


def _git(root, *args):
    return subprocess.run(("git",) + args, cwd=root, check=True, capture_output=True, text=True,
                          errors="replace").stdout


def stable(tag):
    return "-rc." not in tag


def order(tag):
    """The sort key of a release tag: by version, a candidate before its final."""
    numbers = [int(number) for number in re.findall(r"[0-9]+", tag)]
    return numbers[:3], len(numbers) == 3, numbers[3:]


def previous_tag(tag, root=ROOT):
    """The release before `tag` (see the module text), or None for the first release."""
    def older(*args):
        return [name for name in _git(root, "tag", "--list", "v*", *args).split()
                if release_policy._TAG.fullmatch(name) and order(name) < order(tag)]
    candidates = [] if stable(tag) else [name for name in older() if order(name)[0] == order(tag)[0]]
    found = candidates or [name for name in older("--merged", "refs/tags/" + tag) if stable(name)]
    return max(found, key=order, default=None)


def commits(tag, previous, root=ROOT):
    """{commit id: message} for the commits of `tag` that `previous` does not hold, newest first."""
    span = "refs/tags/" + tag if previous is None else "refs/tags/%s..refs/tags/%s" % (previous, tag)
    return dict(entry.strip("\n").split("\n", 1) for entry in
                _git(root, "log", "-z", "--format=%H%n%B", span).split("\0") if entry.strip())


class _Rendered(HTMLParser):
    """The issues of `repo` that a text names, read from GitHub's rendering of it: GitHub decides what is text. A
    number that it took for a reference is a link of class "issue-link", to /issues/n for an issue and to /pull/n
    for a pull request. In code, in the text of a link and for a number that names nothing it writes no such link,
    an HTML comment is not in the rendering, and an author cannot write the link by hand (GitHub drops the class).
    The link counts when the keyword is the text directly before it, with no tag between them but the end of a
    <span>: GitHub puts the closing keyword of a pull request body in one."""

    def __init__(self, repo):
        super().__init__()
        self.issue = re.compile(r"https://github\.com/%s/issues/([0-9]+)" % re.escape(repo), re.IGNORECASE)
        self.before, self.listed, self.hidden, self.closing, self.partly = "", False, 0, set(), set()

    def handle_starttag(self, tag, attrs):
        attrs = dict(attrs)
        link = tag == "a" and self.hidden == 0 and "issue-link" in (attrs.get("class") or "").split()
        closes = link and _CLOSING.search(self.before)
        refers = link and (_PARTLY.search(self.before) or self.listed and _MORE.fullmatch(self.before))
        number = self.issue.fullmatch(attrs.get("href") or "") if closes or refers else None
        if number:
            (self.closing if closes else self.partly).add(int(number[1]))
        # A link to anything else (a pull request, another repository) keeps its place in a list and is dropped.
        self.before, self.listed = "", bool(refers)
        if tag in _HIDES:
            self.hidden += 1

    def handle_endtag(self, tag):
        if tag != "span":
            self.before = ""
        if tag in _HIDES:
            self.hidden -= 1  # an end tag too many leaves it below 0, and the rest is not read

    def handle_data(self, data):
        self.before += data


def references(rendered, repo):
    """(issues the rendered text closes, issues it only refers to), issues of `repo` only."""
    reader = _Rendered(repo)
    reader.feed(rendered or "")
    return reader.closing, reader.partly - reader.closing


def linked_issues(repo, messages, api):
    """({issue number: {"fixed": pull requests that close it, "partly": pull requests that refer to it}},
    the pull requests that were read, lines about what was not read)."""
    owner, name = repo.split("/")
    issues, pulls, notes, ids = {}, set(), [], list(messages)
    for start in range(0, len(ids), 40):
        batch = ids[start:start + 40]
        answer = api("POST", "/graphql", {"query": _QUERY % " ".join(_COMMIT % item for item in enumerate(batch)),
                                          "variables": {"owner": owner, "name": name}})
        if answer.get("errors") or not (answer.get("data") or {}).get("repository"):
            raise RuntimeError("the pull requests could not be read")
        for index, commit in enumerate(batch):
            listed = (answer["data"]["repository"].get("c%d" % index) or {}).get("associatedPullRequests") or {}
            nodes = listed.get("nodes") or []
            # The subject is not asked: "(#n)" may be missing, or name a pull request that never merged this commit.
            merged = [pull for pull in nodes
                      if pull.get("merged") and (pull.get("mergeCommit") or {}).get("oid") == commit]
            if not merged:
                if listed.get("totalCount", 0) > len(nodes):
                    raise RuntimeError("commit %s is in more pull requests than were read" % commit[:12])
                notes.append("commit %s: no merged pull request, not read" % commit[:12])
                continue
            pull = merged[0]
            number = pull["number"]
            pulls.add(number)
            closing, partly = set(), set()
            texts = [api("POST", "/markdown", {"text": messages[commit], "mode": "gfm", "context": repo})]
            # What was reviewed is what counts. After the merge the author can still edit the body, and GitHub
            # takes its closing references from it: both are read only when a maintainer wrote them.
            if (pull.get("lastEditedAt") or "") > (pull.get("mergedAt") or "") and (
                    pull.get("authorAssociation") not in _TRUSTED):
                notes.append("#%d: edited after its merge by an author who is no maintainer; only its commit "
                             "message is read" % number)
            else:
                texts.append(pull.get("bodyHTML"))
                closing = {node["number"] for node in pull["closingIssuesReferences"]["nodes"]
                           if node["repository"]["nameWithOwner"].lower() == repo.lower()}
            for text in texts:
                closes, refers = references(text, repo)
                closing |= closes
                partly |= refers
            for issue in closing | partly:
                entry = issues.setdefault(issue, {"fixed": set(), "partly": set()})
                entry["fixed" if issue in closing else "partly"].add(number)
    return issues, pulls, notes


def announced(repo, issue, api):
    """{tag: pull requests} of the release comments the issue already carries."""
    found = {}
    for page in range(1, 51):
        batch = api("GET", "/repos/%s/issues/%d/comments?per_page=100&page=%d" % (repo, issue, page))
        for comment in batch:
            if ((comment.get("user") or {}).get("login") == "github-actions[bot]"
                    or comment.get("author_association") in _TRUSTED):
                for tag, pulls in _MARKER.findall(comment.get("body") or ""):
                    found.setdefault(tag, set()).update(int(number) for number in re.findall(r"[0-9]+", pulls))
        if len(batch) < 100:
            return found
    raise RuntimeError("issue #%d has more than 5000 comments" % issue)


def _listed(pulls):
    return ", ".join("#%d" % number for number in sorted(pulls))


def comment_body(repo, tag, fixed, partly):
    pulls = fixed | partly
    if not stable(tag):
        says = "The fix for this issue is" if fixed else "A part of the fix for this issue is"
        says += " in release candidate [%s](%s): %s."
    else:
        says = ("Fixed" if fixed else "Partly fixed") + " in release [%s](%s): %s."
    return "%s\n\n<!-- release-issue-comment: %s %s -->" % (
        says % (tag, "https://github.com/%s/releases/tag/%s" % (repo, tag), _listed(pulls)),
        tag, " ".join("#%d" % number for number in sorted(pulls)))


def plan(repo, tag, api, root=ROOT):
    """(lines that say what happens to each issue, [(issue, comment body or None, close it)]). Reads only."""
    previous = previous_tag(tag, root)
    issues, pulls, notes = linked_issues(repo, commits(tag, previous, root), api)
    lines = ["%s (%s), after %s: %d pull requests, %d issues named" % (
        tag, "stable release" if stable(tag) else "release candidate", previous or "no release", len(pulls),
        len(issues))] + notes
    actions = []
    for number in sorted(issues):
        issue = api("GET", "/repos/%s/issues/%d" % (repo, number))
        if issue is None or "pull_request" in issue:
            lines.append("#%d: %s, skipped" % (number, "a pull request" if issue else "no such issue"))
            continue
        before = announced(repo, number, api)
        earlier = set().union(*(done for name, done in before.items() if stable(name) and order(name) < order(tag)))
        fixed, partly = issues[number]["fixed"] - earlier, issues[number]["partly"] - earlier
        if not fixed and not partly:
            lines.append("#%d: an earlier stable release announced %s, nothing to do" % (
                number, _listed(issues[number]["fixed"] | issues[number]["partly"])))
            continue
        body = None if tag in before else comment_body(repo, tag, fixed, partly)
        closes = bool(stable(tag) and fixed and issue.get("state") == "open")
        # An issue is "reopened" from the day somebody reopens it until it is closed again: this run does not
        # close it a second time, whether a merge into main or an earlier run of this release closed it first.
        close = closes and issue.get("state_reason") != "reopened"
        if body or close:
            actions.append((number, body, close))
        lines.append("#%d (%s): %s by %s: %s%s" % (
            number, issue.get("state"), "fixed" if fixed else "partly fixed", _listed(fixed | partly),
            " and ".join(filter(None, ("comment" if body else "", "close" if close else ""))) or
            "already commented, nothing to do", "; it was reopened and stays open" if closes and not close else ""))
    return lines, actions


def apply(repo, actions, api):
    """Comment, then close: an issue is never closed without the comment that says why."""
    for number, body, close in actions:
        if body:
            api("POST", "/repos/%s/issues/%d/comments" % (repo, number), {"body": body})
        if close:
            api("PATCH", "/repos/%s/issues/%d" % (repo, number), {"state": "closed", "state_reason": "completed"})


def github(method, path, body=None):
    """One call of the GitHub API. A GET of something that does not exist answers None."""
    request = urllib.request.Request(
        os.environ.get("GITHUB_API_URL", "https://api.github.com") + path, method=method,
        data=None if body is None else json.dumps(body).encode("utf-8"),
        headers={"Accept": "application/vnd.github+json", "X-GitHub-Api-Version": "2022-11-28",
                 "Authorization": "Bearer " + os.environ["GH_TOKEN"]})
    try:
        with urllib.request.urlopen(request, timeout=30) as response:
            answer = response.read().decode("utf-8")
    except urllib.error.HTTPError as error:
        if method == "GET" and error.code in (404, 410):
            return None
        raise RuntimeError("%s %s answered HTTP %d" % (method, path, error.code)) from None
    if method != "GET" and path != "/graphql":
        # GitHub asks for a second between two requests that create content. A rendering creates none and waits
        # all the same: every POST counts alike against the limit of a minute.
        time.sleep(1)
    return answer if path == "/markdown" else json.loads(answer)  # the renderer answers the HTML itself


def main(argv=None, api=github, root=ROOT):
    parser = argparse.ArgumentParser(description="Comment on the issues a release fixes; close them at a stable one.")
    parser.add_argument("tag", nargs="?", default=os.environ.get("GITHUB_REF_NAME", ""))
    parser.add_argument("--dry-run", action="store_true", help="print what would be done and write nothing")
    args = parser.parse_args(argv)
    try:
        release_policy.release_policy(args.tag)  # fails closed on anything but vX.Y.Z and vX.Y.Z-rc.N
        repo = os.environ.get("GITHUB_REPOSITORY", "")
        if not _REPO.fullmatch(repo):
            raise ValueError("GITHUB_REPOSITORY must be owner/name")
        lines, actions = plan(repo, args.tag, api, root)
        print("\n".join(lines))
        if args.dry_run:
            print("dry run: nothing was written")
        else:
            apply(repo, actions, api)
    except Exception as error:  # visible, and the release that is already published stays as it is
        print("::error::release issue comments: %s: %s" % (type(error).__name__, " ".join(str(error).split())),
              file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
