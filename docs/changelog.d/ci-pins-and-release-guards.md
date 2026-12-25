### Security

- **Published images and releases depend on fewer things that others can change** (`.github/`). Every workflow names
  every action by its full commit hash, and no checkout but the one that pushes a branch leaves the job's token on the
  disk; a test refuses both. A build whose image is pushed no longer reads the shared build cache, which any job on
  `main` can write. A `v*` tag fails when the key of the update check is missing, instead of publishing an API that
  never asks for updates. A triage verdict on a red nightly run counts only from the maintainers named in
  `CODEOWNERS`, no longer from any member of the organisation. The report of a red run goes only into the issue that
  the workflow opened itself. `publish-update.yml` announces only a version whose stable GitHub Release is published,
  a rollback too. Dependabot proposes a new version only when it is at least seven days old; security updates are not
  delayed. An installed site does not change ([docs/ci-release.md](docs/ci-release.md#what-keeps-our-own-files-honest)).
