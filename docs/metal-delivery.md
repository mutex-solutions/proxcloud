# Metal: operator-managed delivery and return

The Stage A portal coordinates the handoff **after an independently managed installation**. It owns the assignment, address hold, delivery and return checkpoints. It does not install an image. The operator connects the machine with the [port of its lease](metal-a.md#attach-and-detach-the-machine). Do not enable this on unqualified hardware. Turning it on is not evidence that the site's wire, power-off guard, image, disks or independent probes are qualified.

## Rental stock setup

With the Metal ledger enabled and a `rental` section in the [site file](metal-a.md#site-file-wire-and-engine), the following routes use the existing operator-only Admin API:

| Route | Request and result |
| --- | --- |
| `PUT /admin-api/v1/metal/machines/{id}/engine` | Set `class` (a slug from the site file), `bmc_address` (the Redfish HTTPS origin), `bmc_username`, `bmc_password`, and `root_disk` (an enrolled disk serial). The machine must be enrolled and not yet prepared or assigned, or quarantined and isolated: a wrong address or login is corrected this way. The response omits the BMC login and address. |
| `PUT /admin-api/v1/metal/projects/{id}/limit` | Set `max_machines` to a nonnegative integer. No limit record means the project is not approved for rentals. Zero blocks new rentals; lowering a limit never cancels existing rentals. Stage A's single dedicated assignment is separate. |
| `POST /admin-api/v1/metal/machines/{id}/prepare` | No body. [Prepare the machine](#prepare-a-machine-for-stock). `202` with the work under way, also to a repeat. |
| `GET /admin-api/v1/metal/machines/{id}/maintenance` | The newest preparation of the machine: `step`, `since`, `waiting_for`, the `reason` of a quarantine, and the proof for each disk. |
| `POST /admin-api/v1/metal/machines/{id}/release-quarantine` | `evidence_ref`, the identifier of your finding. The machine goes through every step again. `202`. |
| `GET /admin-api/v1/metal/stock` | List rental-configured machines for this site, including their class, stock state, and reason when present. Uses the Admin API's `marker` and `limit` pagination. |

Configuration does not make a machine available. Only a verified clean can publish stock. A returning or quarantined rental continues to count against the project limit and retains its holds. After verified cleanup, the return transaction moves the machine back to `available` and releases the lease's address and active holds. The previous assignment remains in the ledger; the next assignment receives a new generation. The Stage A operator routes cannot return a rental to stock, and a retired Stage A machine never comes back. These stock routes do not expose customer ordering.

### Prepare a machine for stock

`prepare` inspects an enrolled machine through the engine, erases **every disk** and makes it `available`. Before you call it:

- Set up and [qualify the Proxmox node](metal-a.md#qualify-a-node). Publish the [port VM template](metal-a.md#stage-a-port-vm-requirements) on it.
- Send the engine settings. `system_id` in the enrolled identity is the last part of the machine's Redfish path: `System.Embedded.1` means `/redfish/v1/Systems/System.Embedded.1`. `serial` and `disk_serials` must read as the install agent reports them.
- Switch the machine off. The portal waits for it and does not switch it off itself, because at that time nothing proves that the BMC belongs to this machine.
- Make the engine's agent API and install media known to the agent by address: it gets no name server, so their certificates need the addresses. On the service network, give both an MTU of at most `wire.mtu`: the agent has no MTU setting, and larger packets do not cross the wire.

A job of the portal then does one step at a time. It saves each request before it sends it, so it goes on after a restart without a second record, port or guess.

| `step` | What happens |
| --- | --- |
| `enroll`, `manage` | One record `metal-<machine id>` in the engine, under a UUID that the portal saved first. The engine logs in to the BMC. |
| `connect` | A port VM of this preparation, first closed. It opens only while the machine is off, to the service network and never to a project. The machine reaches the addresses of `rental.service.allow`; `rental.service.conductorCidr` reaches its agent on TCP 9999. Everything else is dropped both ways. |
| `inspect` | The agent boots. Chassis serial, system ID, data MAC and the whole disk list must equal the enrolled identity. |
| `erase` | At most 30 minutes after that inspection the disk list is compared again, then the engine erases all disks. Large disks without secure erase can take days. |
| `verify` | A second inspection finds the same disks again. Each disk then has `erase_ref`, the entry of the engine's node history that ended the erase, and `confirmed_at`. |
| `power_off`, `disconnect`, `publish` | The machine is off, its port VM is deleted, and stock state, agent address and hold change in one transaction. |

The engine state `available` is never used and proves nothing. The erase follows the engine's and the disks' own means; check a sample of the disks of a new model independently.

**Quarantine.** A difference, a failed state or a step that takes too long ends in `quarantined` with the reason. If the inspection had matched the machine, a power-off request goes out first. If not, no power request is sent, and the reason asks you to check that the machine is off. Then the port VM is closed and deleted. Until Proxmox confirms that, the step is `quarantine_isolate`, the reason is already visible and a release is refused. The agent address stays held. Nothing leaves quarantine by itself.

1. Read the reason. An entry of the node history is at the engine: `baremetal node history get <node uuid> <entry>`.
2. Remove the cause. A disk that is not enrolled must go; an enrolled one must come back. Send the engine settings again if the BMC address or login was wrong.
3. Switch the machine off and call `release-quarantine`.

While a machine is prepared or not isolated, its Proxmox provider cannot be changed or removed.

**Upgrade:** Drain old API writers before applying this schema migration, even if the Metal routes are disabled. The upgrade preserves existing leases as dedicated assignments, including their generation, revision and holds. Older binaries cannot write the new lease states or recreate the old single-lease index. Do not restart old writers against the migrated database.

## Stage A delivery

**Entry.** Deploy this version on all writers before enabling `PROXCLOUD_METAL_DELIVERY_ENABLED=true` alongside the [Stage A ledger and its engine connection](metal-a.md) (the site file or a gateway). Do not roll back writers while a delivery exists. A gateway still allows only the selected node GET at Ironic API 1.93; allow `instance_uuid` in the projection. First hold the dedicated machine and its private address. While it is `manageable` and off, record a matching Stage A Ironic receipt; the latest such read for the lease must identify the managed node without discrepancy. Record the independent offline handover, including the whole identity and disk list. The external installation must preserve the node UUID and `metal-<machine_id>` name and set `instance_uuid` to the RFC 4122 UUIDv5 of `urn:proxcloud:metal:<lease_id>:<generation>` in the URL namespace. Do not infer the hardware identity from these tags.

**Command.** Operator-only `POST /admin-api/v1/metal/leases/{id}/delivery` takes `project_id`, `machine_id`, `generation`, current `revision`, `node_uuid`, a unique opaque `evidence_ref`, and `step`. Omit `proof` for `request_return` and `report_drift`; otherwise include `proof.identity` matching the entire enrolled identity. References identify independently collected evidence, never raw credentials, commands or operator notes.

| Step | Required evidence and engine observation | Durable result |
| --- | --- | --- |
| `prepare_handoff` | `power_off_ref` from an independent power observation; `isolation_ref` proves forwarding closed and previous path gone; `wire_policy_ref` verifies the wire, live **and pending** destination, rule, policy and generation. The assigned node must report `active`, off and idle. | `awaiting_boot_proof`. The machine can be attached now. Not permission to request power. |
| `confirm_delivery` | Independent `boot_access_ref` for disk boot, address, gateway and customer access; `wire_policy_ref` for the customer-only path; `ip` and `gateway` equal the held binding. Same assigned node reports `active`, on and idle. | `delivered` once. `active` alone never delivers. |
| `report_drift` | `evidence_ref` for an operator incident (for example an uncertain port mapping or stale isolation proof); omit `proof`. Requires the current revision and exact adopted assignment, not Ironic or IPAM availability. | `operator_reported_drift` quarantines the lease. Before return, no delivery can follow; after authorized return, the phase is `return_held`, even if isolation was previously recorded. A new `confirm_isolation` is required before retirement. The port of the lease is closed; no address is released. |
| `request_return` | `evidence_ref` records the authorized return; omit `proof`. May also cancel before delivery or request return from quarantine. No engine or IPAM availability required; disabled projects can return. | `return_held`. No further delivery; the port of the lease is closed, address and assignment stay held. |
| `confirm_isolation` | Fresh independent `power_off_ref`, `isolation_ref`, `wire_policy_ref` for the disconnected old path. Same assigned node reports `active`, off and idle. | `isolated`. Refused while a port of the lease is not confirmed closed. No cleaning command is sent. |
| `retire_delivery` | Fresh off/isolation/wire proof, `baseline_ref` for the restored hardware/firmware/media/credentials baseline, `sanitization_refs` for **every** enrolled disk serial after independently verified full-device sanitization. Same mapped node must now report `manageable`, explicitly unassigned, off and idle. | `permanently_retired`; delete the port VM, then release only this lease's exact IPAM row in the transaction. **Never** returns the machine to stock. |

Read `delivery.phase` and `delivery.outcome` in the returned receipt, not the HTTP status. `201` means a checkpoint was recorded. A missing or inconsistent engine observation quarantines the lease; after an authorized return the last return checkpoint is retained. Correct the discrepancy and submit fresh proof at the new revision. A mismatched assignment, local hold or request is refused without overwriting evidence. A failed initial node mapping has no automated rebind: keep the assignment quarantined rather than guess a replacement. No timers release anything.

A drift report freezes portal decisions and closes the port of the lease within the next pass. It does not verify an incident or repair a lost IPAM record, and it cannot close a wire that the portal did not open. Read the port until it is confirmed closed, or isolate the wire at the switch, and investigate through the site's independent process. When the portal itself finds a changed port, it records the same step with the outcome `port_fault`. An existing worker intent stays held and continues to block return. Do not use never-joined cancellation as a shortcut for a quarantined machine. If a concurrent decision commits first, the stale report is refused: reread the lease before reporting again. A report cannot undo a completed retirement.

Exact retries return the original receipt (`200`), including after a lost response or later steps. Changed input at the same revision conflicts. The read and commit recheck the lease, machine, site, phase, project status where required, and IP ownership. Read all receipts at `/leases/{id}/receipts`; the most recent `delivery` receipt gives the workflow phase. `lease.state` remains the Stage A hold state, not a delivery indicator. Once managed, the Stage A transition and readback writers cannot bypass this workflow, even if the delivery flag is turned off. Re-enable the same site to continue. The portal does not authenticate the contents of externally referenced reports, perform billing, or offer self-service rental. Restore or loss of physical evidence requires manual reconciliation; do not use an engine read as proof of safe reuse.
