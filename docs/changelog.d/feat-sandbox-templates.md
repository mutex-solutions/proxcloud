### Added

- New sandbox providers created by Managed services include `browser`, `node`, `claude`, `codex`, `gemini`, `opencode`
  and `amp` at the image digests in `deploy/templates/images.yaml`. An upgrade leaves existing lists alone. To add
  missing names, open the sandbox provider in **Cloud providers**, choose **Add this release's templates that are
  missing**, review the list and save. Only `base` and `code-interpreter` are pulled ahead.
- The **Templates** tab and the API explain separately why builds, digest imports or named snapshots are unavailable.
  A missing template registry no longer looks like an import worker failure (`internal/platform/project`).
