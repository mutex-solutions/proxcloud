# Metal Stage A: operator ledger

This is an offline ledger for preparing a dedicated-machine pilot. It does **not** qualify a site, provision or attach a physical server, allocate a VNet address, open forwarding, turn on power, or authorize going live. Do not attach a server to a project on the strength of a ledger receipt. Proxmox, switch and hardware qualification, live interlocks and IP/network holds are separate work.

## Enable the ledger

Deploy this API version on **all replicas** before enabling Metal. Set `PROXCLOUD_METAL_A_ENABLED=true` (or `proxcloud.metal.a-enabled: true`) to mount the routes on the existing Admin API. With the flag off they are absent. Only the existing Admin API operator credentials can call them. Turning them off leaves inventory, evidence and live deletion holds intact. Do not roll back to a release without the deletion fence while a Metal lease is open; restore an API version with the fence if you need to reconcile a hold.

## Record an assignment

Routes below are relative to `/admin-api/v1/metal`. Use the normal Admin API `data` response envelope and `limit` / `marker` list paging. All reference fields are opaque identifiers (e.g. `OPS-123`), not report content, commands, URLs or credentials.

1. `POST /machines` with `qualification_ref` and `identity`: `site`, `serial`, `system_id`, `data_mac`, `disk_serials`, `switch`, `switch_port`, `wire_vlan`, `proxmox_node`. Record only operator-verified inventory. Each chassis serial, MAC, site switch-port, site wire VLAN and disk serial can appear once. Keep identifiers canonical across enrollment records. `GET /machines` lists enrollment records; `GET /leases` lists assignments.
2. `POST /leases` with `project_id`, `machine_id`, stable `request_id`, and `approval_ref`. This records an operator's approval reference for an existing enabled project. It permits one open assignment per project and one lifetime assignment per machine. A retry with the same project, request ID and payload returns the original lease, not a second assignment; a changed payload is a conflict.
3. Read `GET /leases/{id}` for the current `generation`, `revision`, and state. Submit a `POST /leases/{id}/transitions` with `project_id`, that `generation` and `revision`, `action`, unique `evidence_ref`, and any required `observation`. `GET /leases/{id}/receipts` lists accepted transitions with the operator identity, timestamp and recorded evidence; here the marker is a revision. An exact retry returns the original receipt, even if the lease has moved on. A stale request with different evidence or action does not change the lease.

| Action | Prerequisite | Result |
| --- | --- | --- |
| `verify_offline_handover` | `reserved`, project still enabled; observation matches the complete enrolled `identity`, with `powered_off`, `forwarding_closed` and `previous_path_gone` all explicitly true | `offline_handover_verified`; no network or delivery action |
| `quarantine` | `reserved`, `offline_handover_verified` or `returning`; evidence reference for the uncertainty | `quarantined`; hold remains in force |
| `begin_return` | `reserved`, `offline_handover_verified` or `quarantined`; evidence reference for authorized cleanup/reconciliation | `returning`; hold remains in force, nothing is shut down or erased by the API |
| `retire` | `returning`; complete matched identity and offline observation, plus `sanitization_refs` with one nonempty report reference for every enrolled disk serial and no extra disks | `retired`; the live project hold ends; this machine is never returned to stock |

An observation is a trusted operator assertion about externally collected proof, not a provider measurement. On missing or conflicting proof, quarantine and keep the lease. There is no timeout, forced release, tenant action, rental, automatic cleanup, or return to stock. Keep pending evidence in the operator's approved system and record only its references. The ledger performs no billing.
