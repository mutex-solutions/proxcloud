### Added

- **A tag of the next minor is refused while a release branch holds a fix it lacks** (#716;
  `.github/scripts/release_policy.py`, `.github/scripts/forward_merge.sh`, `.github/scripts/assemble_changelog.py`,
  `.github/workflows/test.yml`; [ci-release.md](docs/ci-release.md#older-release-branches-and-the-forward-merge); no
  product code). A fix made on a release branch reaches `main` by a merge of that branch into `main`. A forgotten
  merge, or one that was squashed, left the next minor without a fix the patch release had, and nothing said so.
  - **The rule.** The tag gate of `docker.yml` and `helm.yml` (`release_policy.py line`) refuses `vX.Y.Z` and
    `vX.Y.Z-rc.N` while a branch `release/vA.B` of an older minor holds commits that are not ancestors of the tagged
    commit: "origin/release/v0.14 holds 2 commits that v0.15.0-rc.1 lacks: merge it forward first". A tag on a
    release branch is not asked about that branch or a newer one, so no tag of `v0.14.x` changes. The push run that
    creates a release branch runs the same rule and is red when the cut lacks a fix.
  - **The notice.** A new job `forward-notice` of `test.yml`, on pull requests into `main` and pushes of `main`:
    "release/vX.Y holds N commits main does not", as a notice and in the job summary. It is no check and cannot
    fail a run.
  - **The duplicate entry.** `assemble_changelog.py check` refuses a fragment whose entry the section of a final in
    `CHANGELOG.md` already holds, and a C4 fragment whose entry the C4 change log holds. That is a fix of `main`
    picked into a release branch and released there: without the check the next release lists it twice.
  - **The script.** `forward_merge.sh release/vX.Y <number>` makes the merge commit on a branch from `main`: it
    keeps `main`'s release value in the BOM, regenerates the goldens, runs the checks, and stops on a real conflict
    (`--continue` goes on after a resolution by hand). It pushes nothing unless `--pr` asks for the branch and the
    draft pull request, and never pushes to `main`.
  - **Not closed by it:** the rule is a file of the tagged commit, so a tag on a commit older than this change is
    not judged by it. Once two release branches exist, a fix on the older one has to be merged into the newer one
    too before its next tag, and the script does not make that merge.

  *Test.* Temporary Git repositories: an older branch that is not an ancestor refuses the tag and the cut, an
  ancestor passes, a pick does not count, a tag on the older branch itself passes, also after the branch got more
  commits, no older branch passes, a shallow checkout is refused.
  The script keeps `main`'s release value, stops on a pin both branches moved and on a
  fragment already released, makes a commit with two parents after which `git log main..release/vX.Y` prints
  nothing, and pushes nothing without the flag; a squashed forward leaves the notice at N > 0. Fixtures for the
  duplicate entry in both change logs. The script was also run once on this repository without pushing: the seven
  commits `release/v0.14` holds today merged into `main` with no conflict, the BOM at `0.15.0-dev`.
