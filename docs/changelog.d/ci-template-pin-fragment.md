### Changed

- **The pull request that pins the sandbox template images passes the change log fragment check** (#760,
  `.github/scripts/assemble_changelog.py`, `docs/ci-release.md`). `sandbox-templates.yml` opens it as
  `github-actions[bot]` and it changes `deploy/templates/images.yaml` alone; the check asked it for a fragment and
  failed the job `rebrand-gate` of `test.yml` on every such pull request (#719, #756). It is now exempt like a
  Dependabot pull request: the change that rebuilt the templates writes the entry. A person's change to the pin file,
  and the bot's change to any other file, still need a fragment.
