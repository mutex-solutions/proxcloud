### Added

- Join, test and open a new Proxmox server. Its node name is closed for customers' servers and volumes before it joins the cluster. One throwaway VM then tests the node's network, and the node opens only after its cluster membership, firewall, storage and the test were checked. `make servers` also looks as root for guests that the portal cannot see. A failure leaves the node closed with the reason, and a server that is not a member and not joining can be [cancelled and enrolled again](../metal-a.md#site-file-wire-and-engine). No API route or page uses this yet.
