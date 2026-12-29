### Fixed

- During a rolling upgrade of a Kubernetes cluster fewer connections to its load balancer wait two seconds: the balancer checks the workers every second instead of every three, so a new worker that does not answer yet is out after 1.5 to 2 s, not 4.5. Each cluster's balancer reloads once after the update of the portal.
