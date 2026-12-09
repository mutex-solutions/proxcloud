### Fixed

- **Kubernetes: sync the Gateway API schema carriers when NGINX Gateway Fabric is enabled** (refs #824). Use server-side apply only for the schema carrier Secrets so Argo CD does not put the oversized HTTPRoute schema in a client-side apply annotation. The tenant schema bytes, non-pruning behavior, and other add-on settings stay unchanged.
