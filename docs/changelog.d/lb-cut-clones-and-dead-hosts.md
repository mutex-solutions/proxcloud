### Fixed

- **A load balancer is not stuck any more when a Proxmox host goes down while one of its appliances is made.** Its create
  stayed in `BUILD` for good, or its delete, its cluster's and its project's were refused without end, and the public address
  went on being charged. The create now goes on with another VM or ends with an error, and the delete works. This also frees load
  balancers that are stuck since before the upgrade. The API log names the unfinished VM (`alert=pve_clone_left`), which only root can
  remove in Proxmox (`docs/cloud-integration.md`, "A clone that was cut off").
- **Replace appliances no longer takes out an appliance whose host is down.** The host may only be cut off from the cluster. The
  old appliance then ran on, both held the public address, and the page read `ACTIVE`. The replace now stops with the reason, the
  other appliance keeps serving, and the page no longer advises a replace in this case. An address that a Kubernetes Service gave up is not
  given to anybody else while such an appliance is out of reach. For a host that never comes back, see
  `docs/cloud-integration.md`, "An appliance whose host is down".
- **Deleting a load balancer with an appliance on a host that is down is refused before anything is destroyed**, also when
  an earlier replace left that appliance behind. Before, the delete could remove the appliances that served and then fail.
