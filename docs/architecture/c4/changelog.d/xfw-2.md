## 2026-12-31: node rules for networks with the customer's own gateway

**What changed:** A script for the Proxmox nodes (`installer/playbooks/files/proxcloud-gateway-nodes.sh`) writes one nftables table, `bridge proxcloud_xfw`, and a systemd unit that loads it before guests start. It drops all traffic between the node and bridges named `xfw*`, and gives their connections a zone of their own. The provider setting `config.network.customerGateway` is a box in the admin console. A provider save takes `config.network` as the locked row has it when it did not change the block, and is refused with 409 when another save changed it too, or when the setting differs from the `expectedCustomerGateway` that its editor saw.

**Why:** The private card of a customer's gateway cannot have an address filter, and all networks of a node share one table of known connections, which Proxmox accepts before every other rule. The rules on the nodes are the boundary between customers for these networks.

**C4 updated:** none. The operator runs the script; the portal neither installs nor reads the rules.
