### Added

- **Managed services: optional S3 gateway chart** (`deploy/charts/proxcloud-services-gateway`). Two HAProxy replicas
  serve one explicit path-style S3 hostname over TLS. The chart requires an existing TLS Secret and an externally
  supplied image digest. It requires a namespace separate from both stores and routes only to the tenant store.
  It limits requests and downloads and keeps administration off the tenant route. It renders nothing by default,
  is not in the platform BOM and changes no installation. Tested with local renders only.
