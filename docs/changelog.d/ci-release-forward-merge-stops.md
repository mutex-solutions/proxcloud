### Changed

- **The forward merge script stops where a reviewer needs it and checks what it could not** (#755;
  `.github/scripts/forward_merge.sh`, `.github/scripts/tests/test_release_policy.py`,
  [ci-release.md](docs/ci-release.md#older-release-branches-and-the-forward-merge); no product code). In the merge of
  `release/v0.14` into `main` (#720) the text merged in silence, a test of `main` failed on the merged tree only after
  the commit, and the fix went into the merge commit by an amend.
  - It runs every test under `.github/scripts/tests` on the merged tree before the commit; a failure stops with the
    `--continue` message. Changes that are not staged and untracked files that are not ignored stop it before the
    tests, since they read the work tree; the start check also counts untracked files. `--no-commit` stops before
    the commit with the merged tree staged, also when Git reports no conflict.
  - A fourth check: no message `main` would take holds a closing word before an issue number.
  - `forward_merge.sh release/vX.Y --check <merge commit>` runs the four checks alone on an existing merge commit,
    against `main` and the release branch as they are then, read once as `refs/remotes/origin/...`. Before them it
    checks the direction, also after the script's own commit: two parents, the first on `main` and not on the
    release branch, the second on the release branch. A merge of `main` into the release branch is refused also
    after a forward merge landed, when it would be a fast-forward of `main` with the branch's release value. The
    script stops before the merge while `main` has no commit of its own since the cut.
  - The draft's body lists the files where the commit differs from Git's own merge and holds the remerge-diff;
    `--body=<file>` puts the hand resolutions and their reasons first.
  - A number whose branch exists here or on `origin` stops and names the next free number, since a pushed branch is
    never rewritten.
  - The guide says to run `main`'s copy of the script.

  *Test.* Temporary Git repositories: a test of `main` that a change of the release branch breaks stops before the
  commit, also on `--continue` until the fix is staged, whether the fix changes a file or is a new file not added
  yet, and an untracked file stops the start; `--no-commit` leaves the merged tree staged and a change by hand lands
  in the merge commit; the check mode passes on the script's commit and refuses a moved release value, a commit that
  is not a merge, a release branch that moved on, a first parent not on `main` (`main` merged into the release
  branch, `origin/main` merged into the forward branch), a first parent on the release branch (`main` merged into
  it, before and after a landed forward merge), a second parent not on the release branch, three parents, and a
  tag or local branch named like `origin/main` or `origin/release/v0.14`; the next forward merge after a landing
  passes in the intended order and is refused with its parents swapped; a `main` with no commit since the cut stops
  before the merge; closing words in three forms stop, `Refs` and other words do
  not; the body holds the notes, the files and the remerge-diff; a taken number names the next free one. The
  script was also run on this repository without pushing: the merge of `release/v0.14` stopped on the one real
  conflict, ran the 304 tests on the merged tree, stopped before the commit with `--no-commit`, and `--check` passed.
