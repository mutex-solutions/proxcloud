### Added

- Registered Kubernetes clusters keep `DELETING` until cleanup is verified. A lost response preserves the original
  control-plane billing cutoff. Unresolved CSI, load balancer, worker or network claims block release. Choose
  gateways at creation; registered cluster names cannot be reused. See `docs/managed-k8s.md`.
