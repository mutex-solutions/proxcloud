### Security

- **A job whose token may write must name its actions by commit** (#752, `.github/scripts/tests/test_ci_outside.py`,
  run by the job `installer` of `test.yml`, `docs/ci-release.md`). The test now fails when, in any workflow, a job
  with a write permission, or with no `permissions` at all, names an action or a called workflow by a tag or a branch
  instead of a full commit hash. Such a job was pinned only because a reviewer read it: a merge brought the issue job
  of a release back with a tag and every test passed. A local action or workflow (`./`) and a job with a read-only
  token may keep a tag. No workflow changes.
