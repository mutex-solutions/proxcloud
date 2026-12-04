### Changed

- **The nightly run of `test.yml` can be started by hand** (#652, `.github/workflows/test.yml`,
  `.github/scripts/release_policy.py`, `docs/ci-release.md`; no product code). GitHub never started the first scheduled
  slot (2026-12-03 19:41 UTC), so `release_policy.py nightly` refused every tag, v0.14.0-rc.1 included. `test.yml` now
  has a `workflow_dispatch` trigger without inputs, and such a run is the nightly run everywhere: every job,
  `go-guest` with `-count=20` and the limits of 320 and 330 minutes, and `nightly-issue` when it is red (on `main`
  only). `release_policy.py nightly` judges the newest completed scheduled run on `main` and every completed run
  started by hand on `main` created at or after it (every one while no scheduled run has completed; more than 100
  refuses): each must be green on its first attempt or named by a triage verdict. Only a newer scheduled run clears a
  red run; a run started by hand never does, and one on another branch never counts. Start it with
  `gh workflow run test.yml --ref main` ([ci-release.md](docs/ci-release.md#starting-the-nightly-run-by-hand)).
