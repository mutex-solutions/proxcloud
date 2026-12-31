## 2026-12-31: BIOS profiles on physical servers

The machine job (`metal.machine/v1`) reads the BIOS through the install engine in every preparation and can change it on a server in stock. New tables: `metal_bios` (last reading, as-found values, applied profile) and `metal_bios_changes` (all attributes before and after a change).

**Why not in the GPU inventory:** that record is immutable and made by the operator. A reading changes with every BIOS change and holds hundreds of attributes, not only lists of values. The inventory stays the operator's word; the job compares it with what the agent sees and refuses to store a contradiction.

**Why a second clean step:** the engine ends a BIOS step without the agent only when the BMC reports a started system. A server with erased disks never does. A harmless step of the agent makes the engine start the agent after the change, which also proves that the server still starts.

**What proves a change:** not the engine's own check of the named attributes, but the portal's comparison of all of them with the reading taken right before.

**Boundary:** no factory reset, no firmware, no value chosen by the portal, no server in a rental.

**Diagrams updated:** component catalog (`c3-components.md`).
