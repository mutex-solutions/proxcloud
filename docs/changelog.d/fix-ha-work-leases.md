### Fixed

- An API replica that loses its shared lock stops issuing Proxmox firewall, network, migration and cluster load balancer changes. Tasks already accepted by Proxmox may finish.
- Template updates and customer uploads now share one upload slot per Proxmox provider. A pending ISO copy blocks both.
- Subnet and network removal revoke the old project's firewall and file share access before releasing the range, also when the removal is interrupted. Default security groups and worker firewalls are used only once their first rules are in place, and load balancer cleanup leaves a reused VM ID alone.
- After an interrupted RustFS bucket create, retry with the same name and Object Lock setting. Project access starts only after the required quota is installed. Deleting the project removes the empty bucket of an interrupted create; a bucket that is not empty stays, and the deletion is reported as incomplete.
