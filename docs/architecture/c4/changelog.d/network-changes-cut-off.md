## 2026-12-31: Network changes that are cut off

- `pve.SecureVM` takes the pin of `net0`, so a public attach leaves the private card's set as it is. `project.ReconcileServerPins`, called by the services sync after the VM inventory is proved, gives a server with an assigned address its pin back (`pve.PinAppNIC`) under the server's admission lock.
- `pve.revokeSubnetAccess` adds the project's ACCEPTs for the remaining subnets before it deletes the rules that name the removed one. A project teardown removes the project's rules once, before its networks.
- `pve.Client` turns Proxmox's refusal of an SDN write for a held SDN lock into `ApplyRefused` and writes the `network_changes_paused` alert. ProxCloud never forces that lock.
- `pve.EnsureProjectZone` reads the pending zones: a project zone whose delete is staged comes back with the values it runs with, and a new zone does not take the VRF number of a zone that still runs.
