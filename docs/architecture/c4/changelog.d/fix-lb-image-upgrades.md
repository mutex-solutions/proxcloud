## 2026-12-29: a pair of appliances survives its image's own upgrades

**What changed:** Keepalived's support files on an appliance (`lbPairFiles`) include five more: two keep `systemd-networkd` off the public NIC and off routes and rules that it did not make, two make `needrestart` reload HAProxy where it would restart it, and leave keepalived and the UDP service alone, and a `policy-rc.d` keeps the package of keepalived from restarting it on the holder. A pass over a cluster's balancer also reads the stored early removals again before each appliance (`lbDrainLate`) and narrows the pools it is about to push, if nothing else in the state changed. The holder can take such a removal before the standby.

**Why:** An unattended upgrade restarted networkd on the holder, which dropped the address, and HAProxy, which cut the open connections. A removal of a leaving worker that was stored during a pass waited for the next pass, some ten seconds into the drain. Nothing new is stored for it: a pass that narrowed asks for another one, which reads the state again. Making Cluster API wait would need a pre-drain hook on every Machine, and a hook that nobody removes stops the worker's deletion.

**Diagrams updated:** None.
