### Changed

- **`main` is at `0.18.0-dev`**: the platform BOM's release and `PortalVersion`. That
  step alone moved no pin; the entries on the platform BOM name those that moved since. A platform installed on a
  build of `main` with the release `0.17.0-dev` is refused by later builds (`bom_unsupported`), as with every `-dev` BOM:
  keep the build that installed it, or Remove and install again.
