### Fixed

- During a rolling upgrade of a Kubernetes cluster fewer connections to its load balancer wait two seconds: the balancer checks the workers every second instead of every three, so a new worker that does not answer yet is out after 1.4 s, not 4.4. Each cluster's balancer reloads once after the update of the portal.
