### Fixed

- **A new load balancer VM on a slow or busy node no longer starts its installation many times over**
  (`internal/cloud/pve/lb.go`, `lbpair.go`, `lblvs.go`). Until `apt-get` ran, every try of the portal, one each 10 seconds,
  started the installation again, and each one first reloaded the VM's systemd four times. Where that took longer than the
  time between two tries, the installations waited for each other and the packages waited with them: the load balancer
  could stay in `BUILD` for many minutes. One installation runs at a time now.
- **A change to a load balancer no longer switches SSH off again on VMs where it is off.** Each change reloaded the VM's
  systemd four times for it. On a busy VM this could take longer than the 30 seconds a change has, and the change was
  reported as not taken. SSH is still switched off, on every VM, whenever it is found on.
- **After the update** nothing has to be done for a load balancer that works: none gets a push for it. One that is in `BUILD`
  while the API is updated goes on installing in its VM, and gets its first configuration from a services sync, as before
  this release: the next one, or the one after it where the VM still installs at that moment. The sync runs every
  15 minutes where the site runs the scheduler (`PROXCLOUD_JOBS_SCHEDULER_ENABLED`, off by default). Without it start the
  sync with `POST /api/v1/admin/job/external-service/sync`, or change the load balancer once its VM is ready.
