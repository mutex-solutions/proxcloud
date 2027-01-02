### Fixed

- After a restart or an upgrade of the portal, a load balancer that was still being set up goes on within about a minute. So does a saved change that had not reached its appliances, and a replace that was cut off is ended. Before, they waited for the next services sync, up to 15 minutes, or for the next change where no scheduler runs. The new maintenance job `loadBalancerResume` does it, also when one of several replicas of the API stops.
- When the portal stopped while it resumed the servers of a project that an operator had enabled, the servers that were left paused are resumed within about a minute. Before, it took up to 30 minutes, and with external billing it did not happen. The new maintenance job `pausedServers` does it.
