### Fixed

- A Kubernetes cluster with GPUs that could not be created no longer uses up the project's GPU quota. The GPUs are free again when the error is shown, or a few minutes later if the management cluster did not answer or the portal was restarted meanwhile. Quota that such creates already hold is given back by itself after the upgrade.
- When the answer to a cluster create was lost but the cluster was made, its GPUs count once. Requests for GPUs in the same project no longer fail with "Quota usage is temporarily unavailable".
