### Added

- **Managed services: sandbox-proxy can serve the operator's own certificate** (#734,
  `internal/platformlife/certificate.go`, `internal/platformlife/sandbox_run.go`,
  `internal/platform/admin/platform_cert.go`, `web/admin`). `spec.sandbox.tls.mode: secret` is no longer refused at the
  save once a certificate is stored: `PUT /api/v1/admin/platform/installations/{id}/certificates/sandbox` takes the
  chain and the key (PEM), checks them as a load balancer certificate is checked, and refuses too a certificate that
  has expired or is not valid yet, one whose first certificate is an authority's, and one that does not name the hosts
  under the sandbox domain, each with its reason; a refused upload leaves the stored certificate as it was. The chain
  and the key are sealed with the data key, bound to the installation, and no answer, log line or audit entry holds the
  key (the audit entry holds the fingerprints). The save refuses `secret` while no certificate for `*.<domain>` is
  stored. The next apply checks it again, writes it into the Secret `sandbox-system/sandbox-proxy-tls` (only
  sandbox-proxy mounts it, on the system machines) and takes the self-signed certificate out of the record and
  `status.sandbox.certificate`; a certificate that expired since stops the run and the proxy keeps the one it serves.
  A replacement changes the Secret and no pod template: sandbox-proxy reads it within a few minutes without a restart.
  The Managed services page offers the choice and the upload under Sandboxes. Tested in CI: the checks
  (`TestOperatorCertificateChecks`, `TestSandboxTLSProblems`), a run against fake clusters
  (`TestApplyServesTheOperatorsCertificate`) and the route against PostgreSQL (`TestPlatformSandboxCertificate`); not
  verified on a lab.
