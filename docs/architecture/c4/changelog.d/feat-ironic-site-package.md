## 2026-12-30: Standalone Ironic site package

One unmodified, digest-pinned upstream Ironic image supplies the one-shot schema migration,
combined API/conductor, separate portal API and HTTPS media server. Dedicated MariaDB is
private to the package. A site operator supplies storage, secrets and separate portal-proxy,
install and BMC paths. No existing installer, application chart or platform BOM uses it.

**Boundary:** offline render evidence only; no hardware, deployment, tenant actions, network
qualification, guarded hand-over or erase verification. See [C2f](../c2-containers.md#c2f-optional-ironic-site-service).
