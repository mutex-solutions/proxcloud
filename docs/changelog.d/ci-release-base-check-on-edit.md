### Fixed

- **A pull request moved from `main` to a release branch is judged against that branch** (#708;
  `.github/workflows/release-base.yml`, `.github/workflows/test.yml` (one comment line),
  `.github/scripts/tests/test_ci_gates.py`,
  `.github/scripts/tests/test_release_policy.py`, `CONTRIBUTING.md`, `docs/ci-release.md`; no product code). A
  change of the base (`gh pr edit --base`) is the event `edited`, which starts no run of `test.yml`, `docker.yml`
  or `security-scan.yml`. A pull request opened against `main` from a branch of `main`, green there, kept its three
  green required checks after the move, and one squash would have carried `main`'s commits into the release branch.
  The new workflow runs the base check of `test.yml` as the check `release-base-check`, for pull requests into
  `release/**` only, on `edited` too: a run against `main` gives no result under that name, and the run of the
  base change fails for a branch of `main`. `edited` is not added to the three gate workflows, where an edit of
  a title would start the whole runs again or put skipped jobs over a red gate.
  - **A repository setting completes it:** the ruleset `release-lines` has to require the check context
    `release-base-check`. Until then the check reports and holds no merge.
  - **Not closed by it:** after a change of the base, `security-gate`, `test-gate` and `docker-gate` are still
    those of the runs against the old base. A push, or a close and a reopen about a minute later, starts them again,
    and whoever merges reads their start times.
  - **Not closed by it:** the result is named by the head commit, not by the base. A branch of `main` rightly
    passes against another release branch that holds `main`'s commits (the next one, on the day of its cut); with
    the same head in a pull request into each, a green result and a red one are on one commit under one name. It
    needs a second branch `release/**`. The owner can restrict who creates one; whoever merges reads in the log of
    the run which pull request and which base it judged (`docs/ci-release.md`).
  - **Known, older than this change:** a run judges the base commit GitHub keeps on the pull request (the tip of
    the base branch when it was opened or got this base) and `main` as it is then. A head that holds newer commits
    of the release branch passes, and is refused once the release branch is merged into `main`. The same in
    `base-check`.

  *Test.* The step of the workflow, run in temporary repositories: a branch made from the release branch and a
  branch with a commit of `main` picked onto it pass; a branch made from `main` after the cut, a base that is no
  release branch and a missing commit are refused. The two limits above are shown the same way: the next release
  branch passes the branch of `main` that the older one refuses, and one base commit and one head pass before the
  release branch is merged into `main` and are refused after it. The workflow's events, branches, token and job
  name are read by `test_ci_gates.py`.
