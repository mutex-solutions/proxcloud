### Fixed

- The customer API reference now includes `clusterDeleteMeter` on Kubernetes detail and list rows.
  Its `acceptedAt` ends control-plane billing; it does not confirm that worker or network cleanup has finished.
  Billing behavior is unchanged. Refs #1045.
