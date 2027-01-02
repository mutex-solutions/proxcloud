### Fixed

- Replacing a worker of a Kubernetes cluster no longer loses a request on the cluster's load balancer because the new worker does not answer yet: beside a worker that is up, a new one gets connections only after two good health checks. Where no other worker is up it gets them at once, as before. It takes effect with the next change of a balancer; no balancer reloads for it.
- A load balancer whose health check moves to another port asks its members on the new port. It kept asking those it already had on the old one, so a Service of a Kubernetes cluster that went from `externalTrafficPolicy: Local` to `Cluster` lost all its workers. A balancer in that state recovers with its next change.
