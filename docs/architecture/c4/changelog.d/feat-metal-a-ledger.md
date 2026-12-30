## 2026-12-30: Metal Stage A operator ledger

**What changed**
- The default-off Admin API routes delegate to `internal/platform/metal`. The primary PostgreSQL database holds immutable machine identity and disk ownership, an exclusive lease, and an append-only operator receipt per accepted transition.
- Reservation and project delete status writes lock the same project row. Unique machine and open-project constraints enforce exclusivity independently of the API replica. A retry returns the original lease or transition receipt. The deletion hold stays active with the routes turned off.

**Boundary:** no provider client, provisioning worker, port VM, address allocation, live proof, tenant route, billing, reuse, or hardware operation.

**Diagrams updated:** component catalog (`c3-components.md`, Metal A ledger).
