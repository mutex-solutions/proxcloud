### Changed

- **`main` is at `0.21.0-dev`**: the platform BOM's release and `PortalVersion` changed, but the pins did not. Later
  builds of `main` refuse to apply changes to platforms installed with the `0.20.0-dev` BOM (`bom_unsupported`), as with
  any replaced development BOM. Keep the build that installed the platform, or remove and reinstall it.
