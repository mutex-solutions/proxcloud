### Fixed

- The status message of a load balancer and the reason a replace stopped no longer show the raw error of a failed call to Proxmox, which named the address of its API. They say in plain words what failed, and the portal's log has the full error.
- The load balancer page says in which order **Replace appliances** works: an appliance that is not in order goes first, and the one that carries the traffic goes last.
