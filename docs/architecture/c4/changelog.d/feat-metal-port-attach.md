## 2026-12-31: Metal port controller

The table `metal_ports` keeps what is wanted of a port apart from what was last read back. An operator's attach or detach and every lease change that ends the customer's use write only the wish, under the same project and lease locks. A pass in the API, one per port at a time under a database lock, opens or closes the port, reads it back and saves the result.

A difference that the portal did not make closes the port and quarantines the lease in one commit. A project that is not enabled closes the port without a quarantine, because a quarantine can only end in a return. An unreachable Proxmox leaves the stage unconfirmed: it neither closes nor reopens anything, and no address, isolation proof or retirement can rest on it. Polling does not replace the wire guard on the node.

A machine has one wire and two possible users of it: the port of a lease and the port of a maintenance (the machine job). The stock state, changed under the lock of the machine row, lets only one of them exist: a maintenance starts only without an active lease, and a machine becomes stock or is retired only after its port VM is deleted.
