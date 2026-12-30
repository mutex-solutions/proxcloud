### Added

- Registered Kubernetes clusters keep `DELETING` until cleanup is verified. A lost response preserves the original
  control-plane billing cutoff. Unresolved CSI, worker or network claims block release. See `docs/managed-k8s.md`.
