### Added

- `make gateway-move TO=vip` moves the volume and load balancer controllers of existing managed clusters to the gateway VIP of a three-host management site, and `TO=first` moves them back before the VIP is removed. It checks the new address from the services cluster first, can attach a test volume in a cluster you name, and continues where it stopped when run again. Before, each cluster's Secret had to be edited by hand.
