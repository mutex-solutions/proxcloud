### Fixed

- A new load balancer whose VM takes longer than 20 minutes to install its packages no longer waits for the services sync, twice at worst: up to 30 minutes with one VM of a pair, or none, in service. The portal keeps trying for two more minutes, and again for two minutes after each sync that finds the install not done. The API log has one line when a new load balancer is not active after 20 minutes. This concerns images without the load balancer packages.
- That install now waits up to an hour for the VM's own package upgrade to end. Before, it gave up at once while the upgrade ran and had to be started again.
