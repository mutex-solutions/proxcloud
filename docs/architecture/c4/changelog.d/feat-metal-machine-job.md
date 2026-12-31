## 2026-12-31: Machine job from enrolment to stock

The portal writes to the install engine for the first time. A durable job, `metal.machine/v1`, works on one machine in a hold of its own (`metal_maintenance`), before any project has it. The generation of the hold fences its agent address, its port VM and its job.

**Why a hold without a lease:** the port VM and the address hold belonged to a lease, but the first erase comes before any lease. The port provider now knows a second kind of port that has no project and cannot open to one.

**What proves an erase:** neither the engine state nor an accepted request. The job asks for the erase by name, takes the engine's own end-of-clean history entry after its request, and finds every enrolled disk again in a second inspection. Without that proof it erases again, at most three times, then quarantines.

**Power:** the first power request leaves only after an inspection matched the machine behind the BMC. Until then a machine that is on is waited for.

**Boundary:** no OS install, customer attachment, return or adoption after a loss of the engine's database.

**Diagrams updated:** component catalog (`c3-components.md`).
