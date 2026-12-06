## 2026-12-06: PR #734 the operator's certificate for sandbox-proxy (behaviour change, no new element)

**What changed**
- Platform runs (`internal/platformlife/sandbox_run.go`): with `spec.sandbox.tls.mode: secret` stage `workload-platform`
  writes the operator's stored certificate into `sandbox-system/sandbox-proxy-tls` in place of a self-signed one, after
  checking it again; one that no longer holds stops the run and the Secret keeps what it serves. Only the Secret
  changes, never a pod template.
- Platform settings (`internal/platformlife/certificate.go`, `internal/platform/admin/platform_cert.go`): new route
  `PUT …/installations/{id}/certificates/{use}` (use `sandbox` only). The check is `pve.CheckLBCertificate` plus three
  refusals (expired or not yet valid, an authority's certificate first, no name under the domain); the certificate is
  sealed with the portal's blob key in `platformSecret`, bound to the installation, the use and the fingerprint. The
  check, the seal and the open are callable for another use.

**Why**
- An operator with a wildcard from an issuer the clients already trust had no way to serve it: the save refused
  `tls.mode: secret`. It is also what the public function proxy of this release needs for its zone.

**Diagrams updated:** none (c3-components.md Platform runs row)
