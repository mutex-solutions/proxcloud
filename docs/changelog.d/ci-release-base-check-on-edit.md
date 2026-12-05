### Fixed

- **A pull request moved from `main` to a release branch is judged against that branch** (#708;
  `.github/workflows/release-base.yml`, `.github/scripts/tests/test_ci_gates.py`,
  `.github/scripts/tests/test_release_policy.py`, `CONTRIBUTING.md`, `docs/ci-release.md`; no product code). A
  change of the base (`gh pr edit --base`) is the event `edited`, which starts no run of `test.yml`, `docker.yml`
  or `security-scan.yml`. A pull request opened against `main` from a branch of `main`, green there, kept its three
  green required checks after the move, and one squash would have carried `main`'s commits into the release branch.
  The new workflow runs the base check of `test.yml` as the check `release-base-check`, for pull requests into
  `release/**` only, on `edited` too: a pull request against `main` has no result under that name, and the run of
  the base change fails for a branch of `main`. `edited` is not added to the three gate workflows, where an edit of
  a title would start the whole runs again or put skipped jobs over a red gate.
  - **A repository setting completes it:** the ruleset `release-lines` has to require the check context
    `release-base-check`. Until then the check reports and holds no merge.
  - **Not closed by it:** after a change of the base, `security-gate`, `test-gate` and `docker-gate` are still
    those of the runs against the old base. A push, or a close and a reopen about a minute later, starts them again,
    and whoever merges reads their start times.

  *Test.* The step of the workflow, run in temporary repositories: a branch made from the release branch and a
  branch with a commit of `main` picked onto it pass; a branch made from `main` after the cut, a base that is no
  release branch and a missing commit are refused. The workflow's events, branches, token and job name are read by
  `test_ci_gates.py`.
