### Fixed

- **Object storage in `internal` certificate mode trusts its own CA on the admin path.** The register stage created
  the internal backup bucket and the `rustfs` provider row with only `spec.objectStore.caCert` as trust, so with the
  default `internal` mode and no `caCert` the portal refused the gateway's certificate (`x509: certificate signed by
  unknown authority`) and the stage failed at its deadline. It now uses `caCert` when set, else the CA the run recorded
  in `status.objectStore.tlsCa`, for both the bucket bootstrap and the provider row. Found on a lab install of the
  v0.16.0-rc.1 candidate.
