### Added

- **Add another Proxmox cluster in Platform setup.** Set the location name and country, then review the suggested tenant range, VLAN tags and EVPN ASN. The console asks before accepting an overlap that requires separate switches and route reflectors. Go live checks the selected cluster in this sync before you choose projects. None are selected by default, even if the original cluster was removed. New projects are not attached automatically unless you turn that on under Projects.
- **Choose the Proxmox cluster for Kubernetes workers** on the provider's Connection tab.
- **Allow public networks by cluster.** A bare network ID still allows it on every attached cluster with that ID. With more than one Proxmox cluster, the project page saves each selection as `serviceId/networkId`. After a rollback, older versions ignore these entries, so they grant no access until an operator saves the list again.
