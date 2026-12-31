## 2026-12-31: Correction and write-off of physical servers

**What changed:** The Metal ledger has two more operator routes. One replaces the recorded identity of a machine, the other retires a machine and ends the rental whose return waits for it. Both take the locks of the machine job (project, lease, machine) and need a machine that was never prepared, or is quarantined with its port VMs proven gone. The unique keys of serial, MAC, switch port and wire cover only machines that are not retired.

**Why:** Every way out of quarantine led through an inspection that compares with the enrolled record. Hardware that had changed or was gone could never pass it, so its lease, address and project were held without an end.

**Boundary:** a write-off records that no erase was proved. It sends nothing to the engine or the machine. During a return the system ID stays fixed, because the job sends power requests before it inspects the machine again.

**Diagrams updated:** component catalog (`c3-components.md`).
