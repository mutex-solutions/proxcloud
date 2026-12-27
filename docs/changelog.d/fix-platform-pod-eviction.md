### Fixed

- The managed platform can replace the Cilium operator, cert-manager pods, ArgoCD servers and Redis cache, and the Kamaji controller 30 seconds after Kubernetes marks a machine not ready or unreachable. The next platform upgrade restarts each of these pods once. Certificate requests and cluster changes may pause briefly. This does not move a volume sooner or change recovery of object storage or the registry. See #1339.
