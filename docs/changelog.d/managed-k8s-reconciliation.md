### Fixed

- Managed Kubernetes rejects node group changes that leave DNS and networking nowhere to run, and names that would make a Kubernetes label too long. Upgrades check the new image hosts and wait for the control plane to finish the previous version before accepting another step.
- After a second suspension, an API replica no longer counts time from the previous resume toward the autoscaler's 30-minute wait for workers.
- The load balancer controller reloads renewed tenant credentials without a restart. Rolling back a Service port through a different API replica no longer waits for the next periodic check.
