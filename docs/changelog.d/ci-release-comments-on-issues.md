### Added

- **A release tells its issues, and a stable release closes them** (#705; `.github/workflows/docker.yml`, job
  `release-issues`; `.github/scripts/release_issue_comments.py`;
  [ci-release.md](docs/ci-release.md#what-a-release-does-to-issues); no product code). A merge into a release
  branch closes no issue on GitHub, so an issue stayed open after its fix was released. Now, after the GitHub Release of a tag exists,
  each issue that a pull request of the release names gets one comment with the release and the pull requests:
  "The fix for this issue is in release candidate vX.Y.Z-rc.N" at a candidate, "Fixed in release vX.Y.Z" at a
  stable release, which also closes the issue. `Closes #n` (or `Fixes`, `Resolves`, or the link on GitHub) marks an
  issue as fixed; `Refs #n` or `Part of #n` gets "Partly fixed in release vX.Y.Z" and leaves it open. A fix that
  reaches the next minor through the forward merge is not announced a second time, a number that is a pull request
  or an issue of another repository is skipped, and a second run writes nothing twice. GitHub is asked for the
  pull request of each commit of the release (the merged one whose merge commit it is), and a commit that has none
  is listed in the job log. The pull request body and the commit message are read as GitHub renders them: an issue
  counts where GitHub shows its number as the link of an issue and the keyword is plain text directly before it, so
  nothing is read in code, in an HTML comment or in the text of a link. An issue
  that somebody reopened gets the comment and stays open. A pull request that was edited after its merge is read
  from its commit message alone, unless its author is an owner, a member or a collaborator. The job is the only one
  of `docker.yml` with `issues: write`, runs after `docker-gate`, and cannot change what the tag published: when it fails the run is
  red, and the script run by hand finishes the work (`--dry-run` prints what it would do).

  *Test.* `test_release_issue_comments.py` (temporary repositories and a fake API, no call to GitHub): the previous
  release of a candidate, of a first candidate and of a final; a fix that came through a merge commit; closing
  against plain reference; a second run; a forward-merged fix; a pull request number; a failed read and a failed
  write; 40 texts as GitHub rendered them (`release_issue_comments_rendered.json`), 30 of them with the keyword in
  code or in the text of a link; a commit whose subject names no pull request, an open one or one merged elsewhere; a
  reopened issue; a body edited after the merge. `test_ci_gates.py` pins the job's condition, order and token. A dry run for `v0.14.0` against this
  repository named the four issues its pull requests close.
