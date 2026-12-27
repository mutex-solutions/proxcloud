### Added

- The S3 gateway and container registry can request a certificate from an existing cert-manager Issuer or ClusterIssuer.
  Set `tls.mode` to `issuer` and supply `tls.issuerRef` with the kind and name. The DNS credentials stay with the issuer.
  The settings require gateway chart 0.5.0 or registry chart 0.2.0 respectively. The platform BOM has not changed.
