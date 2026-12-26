### Fixed

- **A load balancer that cannot get its certificate no longer reads `down` for good after a restart of its VM**
  (`internal/platform/project/cloud_lb_pair_pve.go`, `cloud_lb_pve.go`). While a certificate cannot be put into service (the portal got it
  and it has ended or was revoked, or it cannot be read), the load balancer takes no change and serves what it has. When one of its VMs
  stopped and the portal started it again, that VM stayed `down` on the page, without a reason, until somebody replaced the certificate,
  although it was up and served. The portal now looks at the VMs in this case too, and shows their state, who holds the address, and what
  is wrong with one that is not in order. A load balancer in order reads `ACTIVE`, and the message goes on saying what to do about the
  certificate.
- **The message about the certificate stays** until every certificate is there. When the address moved to the other VM, the page's own
  check of the health replaced it with an empty one.
- **The same after a fault that lasts.** A load balancer also kept an old state while Proxmox refused a firewall rule or an address, or
  while its public network had no usable gateway. One without high availability kept `DOWN` while a change could not be loaded after its
  VM had been started. All of them now show what is so, and the API log has the fault, as before. With high availability the
  message names a change that did not reach a VM for such a reason, and the portal tries it again by itself for two minutes.
- **`DOWN` says why** on a load balancer without high availability that has a change to load. It went on reading that the VM is stopped
  and being started, or that the configuration of before the change is served, while HAProxy did not run.
- **A Service of a Kubernetes cluster gets its address only when the VM that serves it has the Service**
  (`internal/platform/project/cloud_lb_cluster_pve.go`). When only the standby VM had taken a change and the next try failed, a new or
  changed Service read ready before the other VM had it.
- **After the update** nothing has to be done, and no load balancer gets a push for it. A status that is wrong today is put right at the
  next services sync, every 15 minutes where the site runs it.
