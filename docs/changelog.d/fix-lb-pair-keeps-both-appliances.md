### Upgrade notes

- **A load balancer whose VM its record lost heals at the next services sync.** The sync runs every 15 minutes, and a site that updates has to do
  nothing. On an install without the scheduler (`PROXCLOUD_JOBS_SCHEDULER_ENABLED`) start it with
  `POST /api/v1/admin/job/external-service/sync`. It concerns:
  - A load balancer with high availability that reads `DEGRADED`, *One appliance carries the traffic, with no standby*, while two of its VMs run.
    The sync takes the second VM back, and the load balancer reads `ACTIVE` once that VM has its configuration.
    Nothing is built, and the address stays on the VM that serves. A second VM that is stopped is removed instead, and is not billed any more:
    **Replace appliances** then builds the missing one, as before.
  - A load balancer on one VM that reads `ERROR`, *The load balancer's VM is gone*, while its VM is there. It gets its VM back, and the VM is
    started if it is stopped.
- **After Replace appliances stopped because an old VM could not be removed**, the next sync takes that VM back while it still runs, so that the
  load balancer has a standby. It is one of before the replace: press **Replace appliances** again.

### Fixed

- **A load balancer with high availability keeps both VMs while it is created** (`internal/platform/project/cloud_lb_pair_pve.go`,
  `cloud_lb_pve.go`). A services sync that ran while the second VM was being finished could write the load balancer back with one VM. It then read
  `DEGRADED` until somebody replaced its appliances, and the other VM ran on, billed and used by nobody. A change of the listeners that was made
  during the create could be lost in the same way. The create now changes its row one step at a time, under the lock that the sync and every change
  take, and keeps what they wrote. The create of a load balancer on one VM does the same.
- **An API replica that lost the lock of a load balancer writes nothing any more.** One that could not reach the database for a minute could write
  back what it had read before, over the change of the replica that had the lock by then.
- **The VM of a load balancer on one VM is not left behind when its create cannot finish.** When the API stopped, or the database refused the last
  write, the VM ran on, billed, and the load balancer said that its VM was gone.
- **A load balancer with high availability whose record has no public address gets back the one it holds.** Until the platform finds it, the load
  balancer reads `ERROR` and says so. It read `ACTIVE` and served nobody.
- **A write to a load balancer is not dropped when the clocks of two API replicas differ.** The replica whose clock was behind could write so soon
  after the other one that the database left its write out, without an error.
