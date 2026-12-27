### Fixed

- The managed platform plan warns that load balancer addresses may move when it cannot read live ArgoCD state. The run waits for a successful read before it can add machines that answer for those addresses. See #1219.
