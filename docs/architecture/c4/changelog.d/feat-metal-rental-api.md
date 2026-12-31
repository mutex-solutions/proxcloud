## 2026-12-31: Metal rental API for customers

**What changed:** the project API has routes for physical servers (`/project/{id}/baremetal`), behind the existing project permissions and off by default. An order runs its Proxmox checks under the SDN lock first. Then one database transaction takes the project limit, a machine on the node that was checked, the lowest free address and the installation job.

**Why one transaction:** a machine that is reserved before its address is bound stays taken for ever when the process stops in between.

**Power is a machine job.** The one-job-per-machine rule already keeps installation, return and adoption apart, so a power request cannot race a return. A return that arrives in the middle waits until the request that has left was carried out. The job holds no agent address: a site that is busy with installations must not block a customer's power button.

**The port of a rental has two owners in turn.** The machine job opens it and deletes it. Between delivery and return the port controller watches it, closes it for a suspended project and quarantines the rental on drift. Both change it under the lock of the port.

**Bound on work at a site:** no new limit. An installation, a return and a preparation each hold one agent address of the site file, and a project's limit counts a rental until its machine is erased.

**Boundary:** no GPU machine, vendor ISO, console or resize.

**Diagrams updated:** component catalog (`c3-components.md`).
