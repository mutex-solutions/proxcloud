### Fixed

- **A node that is down no longer holds up network changes of other customers.** Deleting a security group is refused while a node
  of the site is down. Before it refused, the portal asked that node about each of its VMs and waited every time, and the deletion
  of a project did so every minute. Meanwhile other customers could get "Another network change is being applied". The
  refusal now comes at once when Proxmox lists the node as offline. In the first minute, before it does, the portal waits once and
  not for every VM.
- **The services sync of a large site gets to its checks of the providers.** With an import store on the nodes' own disks
  (such as `local`), the sync listed it on every node once for each project. It now lists it once in a run. A run that does
  not get to every project in time still checks the firewall, load balancers, isolation and worker firewalls of each provider, and ends
  what a stopped API process left in the way of new servers. Before, it left all of that out.
