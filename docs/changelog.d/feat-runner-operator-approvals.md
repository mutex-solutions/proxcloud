### Added

- An operator can approve the GitHub runner image and the own site without a new release: `PROXCLOUD_GITHUB_RUNNER_APPROVALS_FILE` names the image digest and the approved site records. The digest alone already allows the import and the smoke test. Without the file everything stays closed, as before. What is approved goes to the log and the audit trail at every start ([how](docs/github-runners.md#approve-the-image-and-the-site)).
- A site record may mark a case as `trial` for at most 14 days, so that the cases that need running runner VMs can be measured with the portal itself. The runner fleet view shows such a site as on trial and until when.
- The build inputs of the runner image are pinned: the runner, Go, the dated Ubuntu cloud image and the preloaded Docker images. `images/build.py --os ubuntu-2404-runner` no longer refuses.

### Fixed

- The runner site file can come from a Kubernetes Secret: a link and read permission for others are accepted, a file that its group or everyone may write is refused. The log now says why a site file is refused and names the commitment of a record that is not approved.
