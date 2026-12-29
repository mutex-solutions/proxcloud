### Fixed

- When a load balancer pool keeps a healthy member, HAProxy now waits for new members to pass their health checks before sending them traffic. During a Kubernetes worker replacement, a new worker could otherwise delay connections by two seconds while its node port was not yet ready. A new pool, a full replacement and a pool without checks still serve immediately.
