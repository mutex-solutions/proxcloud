### Fixed

- **A load balancer whose stopped VM was started again no longer reads `DEGRADED` for another 15 minutes**
  (`internal/platform/project/cloud_lb_pve.go`). With high availability, the services sync starts a VM that is stopped. The load
  balancer then read *its VM is stopped; starting it* until the sync after that one, long after the VM was back. The portal now looks
  again until the load balancer is in order, up to six times, with 20 seconds before each, and brings the VM what it missed while it
  was off. It does not stop at a VM that answers before its services run. A change you make meanwhile gets six
  tries of its own. What is not in order by then waits for the next sync, as before, and the log has one warning about it. The check
  of the certificates, which can start such a VM too, does the same. Nothing has to be done after the update. A VM that stops is
  still found by the next services sync.
- **Small races in what is new in this release:**
  - Two API replicas whose clocks differ can no longer both finish the rollback of a function (`cloud_function_deploy.go`).
  - What a project has stored in the container registry is billed from the moment the portal stores the size. An hourly charge that
    runs late now comes to the same amount as one on time, and the first bill begins with the first size (`registry.go`).
  - Autoscale stores no new size of a full database when somebody resizes it, or changes its ceiling, at the same moment. The next run
    looks again (`internal/cloud/dbaas/autoscale.go`).
  - Opening a certificate whose DNS access is there now no longer wakes the orders of other certificates, which wait after a failure
    (`cloud_cert_issue.go`).
  - DNS records that the portal has never looked at come first in its check, not last (`internal/cloud/dnsnames/engine.go`).
