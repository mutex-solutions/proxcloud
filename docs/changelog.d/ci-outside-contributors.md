### Changed

- **A pull request from a fork shows its security-scan summary, and Helm lint needs no registry login** (#717,
  `.github/workflows/security-scan.yml`, `.github/workflows/helm.yml`). The job `security-summary` also writes the
  text of the pull request comment to the run's summary page: the comment job is skipped for a fork, whose token
  cannot write, so that contributor had no summary. The `lint` job of `helm.yml` no longer logs in to `ghcr.io` and no
  longer asks for `packages: read`: the chart's dependencies come from Docker Hub and two https repositories, read
  anonymously.
- **Contributing from a fork is described** (#717, `CONTRIBUTING.md`, `docs/ci-release.md`, `SECURITY.md`,
  `.github/CODEOWNERS`). `CONTRIBUTING.md` says what a first pull request from a fork meets: a maintainer approves
  every run, the checks run with a read-only token and no secret, and what is skipped there by design.
  `docs/ci-release.md`, "Pull requests from outside the organisation", holds the maintainers' checklist before a run
  is approved. `.github/CODEOWNERS` requests the maintainers' review for `.github/` and `images/` on a pull request
  that is not a draft and whose base branch holds the file; no rule requires that review yet. A report about the CI
  or the build runners goes the private way of `SECURITY.md`.

### Security

- **The workflow files are tested for what a pull request from outside may reach** (#717,
  `.github/scripts/tests/test_ci_outside.py`, run by the job `installer` of `test.yml`). The test reads every
  workflow and fails when one starts on an event that runs with the repository's rights on outside input
  (`pull_request_target`, `workflow_run`, `issue_comment` and the like); when a workflow that runs for a pull request
  names a runner that is not GitHub-hosted, declares an environment, reads a secret other than `GITHUB_TOKEN`, or has
  a job with a write token that no condition keeps away from a pull request and from the merge queue; and when one
  of the three image build workflows gets a trigger other than a dispatch, the schedule and its one push filter. It
  guards against a mistake in this repository's own files. A fork can change its copy of the workflows and of the
  test, so the maintainer's approval of each run stays the control for those.
- **Actions in the jobs that publish or hold the build secrets are pinned to a commit** (#717, `docker.yml` jobs
  `build` and `release`, the five publish jobs of `helm.yml`, `sandbox-templates.yml`, `vm-templates.yml`,
  `k8s-node-templates.yml`). `actions/checkout`, `actions/upload-artifact`, `docker/setup-buildx-action`,
  `docker/build-push-action`, `docker/login-action` and `azure/setup-helm` were named by a major tag, which its owner
  can move; each is now the commit that tag pointed to on 2026-12-05, with the version in a comment. No version
  changes. Dependabot keeps the pins current. The jobs with a read-only token keep their tags for now.
