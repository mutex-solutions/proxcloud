### Upgrade notes

- After the update of the portal, each load balancer pair gets new support files with its next pass. keepalived reloads once on each appliance, the standby first, and no address moves. The files count from the next restart of the appliance's network service.

### Fixed

- **An automatic upgrade inside a load balancer no longer moves its address or cuts open connections.** On Ubuntu images a restart of `systemd-networkd` removed the public address from the appliance that held it, and `needrestart` restarted HAProxy. Now networkd leaves the public network card alone, and HAProxy is reloaded instead: new connections use the upgraded libraries and open ones go on.
- An upgrade of the `keepalived` package no longer restarts it on the appliance that holds the address. That appliance runs the old version until it restarts or you replace the pair's appliances. On both appliances, keepalived and the UDP service also keep a replaced system library until the appliance restarts. A load balancer on one VM (`ha: false`) is unchanged: an upgrade can still restart its HAProxy.
- When a Kubernetes worker is replaced, the load balancer stops sending it new connections one round of updates earlier if another worker has just joined.
