### Changed

- **Change log entries are fragments, joined at the release** (#625, `.github/scripts/assemble_changelog.py`,
  `.github/scripts/ci_changes.py`, `.github/workflows/test.yml`, `docs/ci-release.md`; no product code). A pull
  request no longer edits `CHANGELOG.md` or `docs/architecture/c4/CHANGELOG.md`: it adds its entries as
  `docs/changelog.d/<slug>.md` (sections `### Upgrade notes`, `### Added`, `### Changed`, `### Fixed`, `### Security`)
  and, for an architecture change, `docs/architecture/c4/changelog.d/<slug>.md`. The release pull request of a final
  runs `assemble_changelog.py join X.Y.Z YYYY-MM-DD`, which writes the section `## [X.Y.Z]` from them (sections in that
  order, entries in merge order, byte for byte), puts the C4 entries on top of the C4 change log, newest date first,
  and deletes the fragments; a candidate keeps them. The `rebrand-gate` job of `test.yml` fails a pull request that
  changes the product without a fragment (tests, documentation and CI under `.github/` alone need none, nor a
  Dependabot pull request), one that edits either change log without being a release pull request, and a fragment
  that does not parse. Two open pull requests no longer change the same lines, so merging `main` into a branch stops
  conflicting on the change logs.
  `CHANGELOG.md` alone no longer runs `go-test`: only a release pull request edits it, and a release sets the BOM's
  release line, which does. A branch opened before this change converts its entries while it merges `main`
  ([ci-release.md](docs/ci-release.md#a-pull-request-opened-before-the-fragments)).
