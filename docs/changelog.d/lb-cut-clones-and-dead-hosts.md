### Fixed

- **A load balancer is not stuck any more when a Proxmox host goes down while one of its appliances is cloned.** Its create
  stayed in `BUILD` for good, or its delete, its cluster's and its project's were refused without end, and the public address
  went on being charged. The create now goes on with another VM, on another host when one can take it, or ends with an error,
  and the delete works, also while the host is still down. This also frees load balancers that are stuck since before the
  upgrade. The API log names the unfinished VM (`alert=pve_clone_left`), which only root can remove in Proxmox
  (`docs/cloud-integration.md`, "A clone that was cut off"). An appliance whose clone had ended is still waited for until its
  host is back.
- **Replace appliances no longer takes out an appliance whose host is down.** The host may only be cut off from the cluster. The
  old appliance then ran on, both held the public address, and the page read `ACTIVE`. The replace now stops with the reason,
  also while Proxmox still lists a host as online that does not answer. The other appliance keeps serving, and the page no
  longer advises a replace in this case, nor when it could not reach the appliance and does not know yet why. The message of a
  load balancer now names an appliance that an earlier replace left on such a host. An address that a Kubernetes Service gave up
  is not given to anybody else until that appliance is removed. For a host that never comes back, see
  `docs/cloud-integration.md`, "An appliance whose host is down".
- **Deleting a load balancer with an appliance on a host that is down is refused before anything is destroyed**, also when an
  earlier replace left that appliance behind. Before, the delete could remove the appliances that served and then fail.
