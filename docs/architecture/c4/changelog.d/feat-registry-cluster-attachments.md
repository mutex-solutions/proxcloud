### Project registry: managed Kubernetes attachment controls

- The project API owns audited, same-project registry attachment writes in `registry_attachments`, keyed by registry provider, Kubernetes provider and cluster external ID. The console picks cloud resource IDs. Attachment writes are independent of the tenant API; the token exchange checks the saved grant on every request.
- The portal reads the owned Kamaji Application and tenant API for worker readiness and namespace discovery. Repair reapplies only the chart's registry audience role and node group binding. Cluster deletion and project teardown remove attachment rows; the legacy pull Secret API is unchanged.
