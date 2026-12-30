# Metal Stage A: operator ledger

This ledger prepares assignments for a dedicated-machine pilot. An operator can reserve a private VNet address in portal IPAM after a read-only Proxmox check. Neither the binding nor a handover receipt qualifies a site, attaches a server, configures a NIC, opens forwarding, changes power, or authorizes going live.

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

## Optional: hold one private IPv4 address

While the lease is `reserved`, `POST /leases/{id}/network` with `project_id`, `generation`, `revision`, `service_id`, `vnet`, `cidr` and `ip`. The VNet is the Proxmox ID, not the display name. Use the existing enabled project, its provider in the machine's site, and a free static host address on its per-project EVPN network. The portal checks VNet ownership, pending changes, subnet, pinned node, provider isolation rules and static pool via read-only calls. It does not check the physical wire, per-port firewall, effective traffic or power. A failure leaves the machine assigned without a new address; either correct the request or quarantine it.

A first success returns `201` with the observed gateway. `GET /leases/{id}/network` or an exact POST retry returns the stored receipt, even after retirement; a different binding conflicts. The receipt is historical evidence, **not** proof of current connectivity or ownership. Check the lease state separately.

The address remains held on return, quarantine, disable and when the API flag is turned off. It blocks VNet deletion and subnet changes; provider deletion and operator changes of provider network/connection identity are fenced. VM orphan cleanup cannot release it. Only evidence-backed permanent retirement releases the matching IPAM row, in the same transaction. If ownership cannot be confirmed, retirement fails: reconcile instead of deleting the IPAM row. Do not roll back any API or cleanup worker to a version without these guards while a binding is open.

## Optional: compare an offline lease to an Ironic node record

This operator check is for a dedicated Stage A machine expected to be `manageable` and off. It compares **records**, not hardware. It does not deploy, discover a machine, verify a handover, check controller history, or qualify a site's install or cleaning path.

The route is absent unless the Metal ledger is enabled and **both** `PROXCLOUD_METAL_IRONIC_SITE` (exact enrolled site) and `PROXCLOUD_METAL_IRONIC_GATEWAY_SOCKET` (absolute Unix socket path) are set. Configure all API replicas consistently. A trusted, site-specific gateway must already exist: protect its socket and parent directory from other writers; forward only the selected node GET to the portal-side API of unmodified Ironic, verify upstream HTTPS with the site's CA, and authenticate with the operator-managed service identity. Do not forward to the conductor-side agent listener. The API has no TCP fallback, upstream credentials or environment proxy; this feature does not provision the gateway. Before using the route, independently map the chassis and node UUID to the lease and require the node name `metal-<machine_id>` in Ironic. A matching name is not physical identity proof.

`POST /leases/{id}/ironic/reconcile` with `project_id`, `machine_id`, `generation`, current `revision`, a canonical lowercase `node_uuid`, and a new opaque `evidence_ref`. No endpoint or observed facts are accepted from the caller. For a current, enabled, nonretired assignment the controller requests selected node fields via `GET /v1/nodes/{uuid}` at microversion `1.93`. It takes no DB locks across the GET and checks the assignment again before committing.

* `201` records the `reconcile_ironic` receipt and advances the ledger revision. `engine_record_only` means the UUID and name matched and the record said manageable, off, not in maintenance, with no target state. It **preserves** the prior lease state, including quarantine. Anything else, including an unavailable gateway or incomplete response, records a bounded reason and **quarantines** the lease. Inspect the receipt state, not the HTTP success code. No remote error text is stored.
* An exact retry returns the original receipt (`200`) without consulting the engine again. A conflicting command or a changed assignment is refused; re-read the lease and receipts before deciding whether to start a fresh observation. A canceled request or database failure may leave no receipt. No background retry runs.
* Read past records from the existing receipts endpoint. Independent identity, power, wire, previous-path and disk evidence is still required for offline transitions. No outcome permits opening a port, starting a machine, releasing an address or reusing a server. If the engine or its database was restored, stop external work and investigate; this read is not recovery authorization.

For an operator-managed installed server, the separate [delivery and return controller](metal-delivery.md) can take ownership of the ledger transitions. It does not enable provisioning or a hardware writer.
