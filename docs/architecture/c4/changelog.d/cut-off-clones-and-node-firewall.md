## 2026-12-31: Security groups are checked against the whole cluster, and cut off clones end their jobs

Every delete of a cluster security group (customer, project teardown, worker group release, sandbox generations) goes through `Service.vmsNaming` under the provider's firewall lock. It refuses while a clone of one of the owner's VMs runs, then reads the rule list of every VM the token sees. An unfinished clone of the portal in no pool loses the reference; any other VM outside the owner's pool refuses the delete. When nothing is found, a clone that starts later cannot carry a reference, because references leave a VM that can be cloned only under the same lock.

The rebuild and image jobs treat a clone that has no running task and is still locked, or hidden from the token, as cut off (`Client.interruptedClone`). They end with a fault and name the VM to the operator. Images carry no security group references, so a clone of an image has none to leave behind. The services sync optionally reads the log of each node's firewall service and reports a node that cannot apply its rules in `config.firewallEnforced`.

**Diagrams updated:** none; no element moves.
