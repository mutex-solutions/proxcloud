### Fixed

- **An upgrade no longer blames the release for a failed chart download.** When ArgoCD could not download or render the
  new cluster chart, stage 7 ended with `unexpected_rollout` and said that the chart would replace the control plane.
  The run now waits, shows ArgoCD's error, asks ArgoCD to compare again, and goes on by itself once the chart loads. It
  still stops an upgrade that would replace machines, and a failed comparison no longer passes that check.
- **Corrected settings or a corrected release take effect at once after a failed sync.** ArgoCD repeats a failing sync
  for about 40 minutes with the old chart version and values, and until then every **Retry** failed with the old error.
  The run now ends that sync, so that the new settings are synced.
