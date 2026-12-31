## 2026-12-31: Ports of rentals open again after a node restart

The port controller tells a port VM that only stopped from one that was changed. The provider reports a restart only when every recorded and every set value is as it was.

**Why the state is saved first:** the controller records the restart before it takes a link down. A process that stops half way so never takes its own change for one from outside.

**Why the node qualification does not hold it:** a restart still ends the qualification for new uses. The guard on the node loads the wire rule at every start or keeps the wire down, so a port that was open there needs no new test by an operator. Any other change of the node does.

**Way back from a port fault:** the machine job's `Restore` checks the engine's record, has the old port VM deleted and commits receipt, lease state, wanted port and a new billed row together. The port controller then opens the port like any other.

**Machines bound to a cluster:** their leases are Stage A leases, and they follow the same way until the detach has ended. The rules of the binding count as recorded values and are set again before the port opens.

**Boundary:** Other Stage A leases keep the strict rule. An installation or a return that is under way on the node is not changed by this.

**Diagrams updated:** component catalog (`c3-components.md`).
