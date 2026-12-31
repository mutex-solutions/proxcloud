## 2026-12-31: Wire bridge and guard on Metal nodes

The Admin API generates a root command for a Proxmox node that carries machine wires. As with the node leg, the portal holds no root credential, so an operator pastes it. The command writes an nftables table, a guard, a systemd service with a 15-second timer, and the VLAN-aware wire bridge in `/etc/network/interfaces.d/zz-proxcloud-wire`.

**Why a guard on the node:** Proxmox brings a bridge up even when a command before it fails, and the API shows no nftables rule. The guard is the only place that decides. It runs before and after the bridge comes up and in the timer, reads the rule back after a load, and otherwise sets the bridge down and drops the frames of the port, so that a network reload does not open the wire for a moment. It never opens a closed bridge itself.

**Boundary:** the portal does not know whether the command was run. Neither the generated text nor the timer allows a port to open; the operator's check on the node and the node qualification do.
