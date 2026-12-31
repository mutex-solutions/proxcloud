### Fixed

- The installer's preflight refuses the Vault settings under `proxcloud.portal_values` that the portal chart would not
  render, and `api.extraEnv` names that the installer or the chart already set. Stage 40 now fails when Argo CD cannot
  render the portal Application or has not applied its API Deployment; before, a settings-only `make upgrade` could
  report success while the old settings kept running.
- The customer ISO guide pins the staging directory Job with `nodeSelector`: with `nodeName` the claim stayed `Pending`.
