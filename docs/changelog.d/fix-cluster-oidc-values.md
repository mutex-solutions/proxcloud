### Upgrade notes

- **Sign-in values of a managed Kubernetes cluster are checked.** The upgrade changes no cluster and restarts nothing:
  a cluster with a value that the check refuses keeps it until its next `SET_OIDC`. An `http` issuer, a client id with
  a space and an algorithm list with spaces are now refused with `400`.
  The same holds for the `sso` values of a managed OpenSearch at its next `SET_SSO`.
- **Known limit:** the cluster chart writes a prefix that ends with a colon, and so its default `oidc:`, as a YAML key and not
  as an argument. Send both prefixes without a colon at the end, for example `oidc-` ([docs/managed-k8s.md](docs/managed-k8s.md)).

### Fixed

- **A database or a user cannot have a name that YAML does not read as text** (`internal/cloud/dbaas/config.go`):
  `true`, `false`, `yes`, `no`, `on`, `off`, `y`, `n` and `null` answer `400` for PostgreSQL, MariaDB and Valkey. The
  operator refuses such a name, and with it every later change of the database.

### Security

- **The OIDC values of a managed Kubernetes cluster are checked before they are stored**
  (`internal/cloud/kamaji/values.go`, `internal/platform/project/cloud_kamaji.go`), at create and by `SET_OIDC` alike:
  an `https` URL as the issuer, only the signing algorithms that the Kubernetes API server knows, and no spaces, line
  breaks or quotes in any value ([docs/managed-k8s.md](docs/managed-k8s.md)). The cluster chart writes them without
  quotes, so other text could change what is rendered.

- **The `sso` values of a managed OpenSearch are checked the same way** (`internal/platform/project/cloud_dbaas.go`),
  at create and by `SET_SSO`: each stays one value in the settings of Dashboards.
