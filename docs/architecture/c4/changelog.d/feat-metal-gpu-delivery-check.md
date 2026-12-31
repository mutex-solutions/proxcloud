## 2026-12-31: GPU check before the delivery of a rental

The machine job (`metal.machine/v1`) has one more step, `install_gpu_check`, between the first boot and the delivery of a server with recorded cards. It waits for a GPU comparison recorded since the step began. The newest one decides, by the result of each card.

**Why the existing comparison:** it already holds link, diagnostics, throttling and fabric state for each card. Its time tells a check of this start from an older one, so there is no new record.

**Why not the BIOS values:** they are tuning. A preparation verifies an applied profile; a missing card or a weak link is a fault.

**Boundary:** the portal has no login to the installed system. An operator measures, the portal checks what was recorded and when.
