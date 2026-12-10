### Fixed

- **Kubernetes: sync the Gateway API schema carriers when NGINX Gateway Fabric is enabled** (refs #824). Tenant cluster chart `proxmox-kamaji-cluster` 0.1.21 uses server-side apply only for the schema carrier Secrets so Argo CD no longer puts the oversized HTTPRoute schema in a client-side apply annotation. The tenant schema bytes, non-pruning behavior, and other add-on settings stay unchanged. New tenant clusters get it once that chart is published and pinned by the platform BOM; existing clusters keep their chart pin.
