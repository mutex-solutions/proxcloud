### Fixed

- **Replace appliances** never destroys the appliance that carries the traffic while the other one is not ready. Before, a second try after a replace that stopped could take the address down until a new appliance was built.
- **Replace appliances** is refused with the reason, before anything is destroyed, when a new appliance could not be built: the flavor is not active, or the image or the public network is not available.
- A replace that was cut off by a restart of the portal no longer blocks **Replace appliances**, `converged` and the drain of a cluster's workers. The next check of the load balancer ends it.
- The reason a replace stopped stays on the page, and in the new field `replaceFault`, until the next replace starts.
