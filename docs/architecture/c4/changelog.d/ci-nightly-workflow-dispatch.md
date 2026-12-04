## 2026-12-04: the nightly run can be started by hand (#652, CI only, no new element)

**What changed:** no container, component, relation or behaviour of the product.

- `.github/workflows/test.yml`: trigger `workflow_dispatch` (no inputs); every condition on `schedule` also holds for
  it (`-count` 20, limits of 320 and 330 minutes); `nightly-issue` (`issues: write`, no checkout) runs on a red
  nightly run of `refs/heads/main` only.
- `.github/scripts/release_policy.py`: command `nightly` judges the newest completed `schedule` run of `test.yml`
  on `main` and every completed `workflow_dispatch` run on `main` created at or after it (all of them while no
  scheduled run has completed); each red one needs a triage verdict naming it, so only a newer scheduled run clears
  a red run and a run started by hand never does; a run on another branch never counts.
- Tests: `test_release_policy.py`, `test_go_test_split.py`, `test_ci_gates.py`. Docs: `docs/ci-release.md`.

**Why:** GitHub never started the first scheduled slot, and the tag gate refused every tag while no nightly run had
completed. Anyone who can start a workflow can already push to the repository, so a run started by hand adds no
new trust.

**Diagrams updated:** none (no element changed).
