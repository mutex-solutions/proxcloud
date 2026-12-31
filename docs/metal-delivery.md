# Metal: delivery and return

There are two ways to hand over a physical server:

- **Rental:** with a `rental` section in the site file the portal does all of it through the install engine: [stock](#rental-stock-setup), [installation and delivery](#installation-and-delivery-of-a-rental), [power and suspension](#power-and-suspension), [return and erase](#return-of-a-rental). Customers of approved projects can [do this themselves](#self-service-for-customers).
- **[Stage A delivery](#stage-a-delivery):** you install the server yourself and connect it with the [port of its lease](metal-a.md#attach-and-detach-the-machine). The portal owns the assignment, the address hold, the delivery and return checkpoints and that port. It does not install an image.

Do not enable either on unqualified hardware. Turning it on is not evidence that the site's wire, power-off guard, image, disks or independent probes are qualified.

## Rental stock setup

With the Metal ledger enabled and a `rental` section in the [site file](metal-a.md#site-file-wire-and-engine), the following routes use the existing operator-only Admin API. A signed-in operator finds them on the console page [Physical servers](metal-a.md#operator-console):

| Route | Request and result |
| --- | --- |
| `GET /admin-api/v1/metal/projects` | The projects with a limit: `project_id`, `max_machines` and `rentals`, the rentals that count against it now. Pages like the stock. |
| `GET /admin-api/v1/metal/site` | The site file as the API read it, of the engine only its `url`. It needs only a site file, no `rental` section. |
| `PUT /admin-api/v1/metal/machines/{id}/engine` | Set `class` (a slug from the site file), `bmc_address` (the Redfish HTTPS origin), `bmc_username`, `bmc_password`, and `root_disk` (an enrolled disk serial). The machine must be enrolled and not yet prepared or assigned, or quarantined and isolated: a wrong address or login is corrected this way. The response omits the BMC login and address. |
| `PUT /admin-api/v1/metal/projects/{id}/limit` | Set `max_machines` to a nonnegative integer. No limit record means the project is not approved for rentals. Zero blocks new rentals; lowering a limit never cancels existing rentals. Stage A's single dedicated assignment is separate. |
| `POST /admin-api/v1/metal/machines/{id}/prepare` | No body. [Prepare the machine](#prepare-a-machine-for-stock). `202` with the work under way, also to a repeat. |
| `GET /admin-api/v1/metal/machines/{id}/maintenance` | The newest preparation of the machine: `step`, `since`, `waiting_for`, the `reason` of a quarantine, and the proof for each disk. |
| `POST /admin-api/v1/metal/machines/{id}/release-quarantine` | `evidence_ref`, the identifier of your finding. The machine goes through every step again. Also takes an `available` machine out of stock and prepares it again. `202`. |
| `PUT /admin-api/v1/metal/machines/{id}/identity` | The whole `identity` and a `qualification_ref`, as for the enrollment, and `root_disk` when the old one is not among the disks. [Correct the record](#a-machine-that-was-repaired-or-cannot-be-repaired) of a machine that was never prepared, or is quarantined and isolated. |
| `POST /admin-api/v1/metal/machines/{id}/retire` | `evidence_ref`. [Write the machine off](#a-machine-that-was-repaired-or-cannot-be-repaired), under the same conditions. `200` with the machine, also to a repeat. |
| `POST /admin-api/v1/metal/leases/{id}/return` | `project_id` and `evidence_ref`. [Return a rental](#return-of-a-rental), delivered or not. `202` with the receipt of the first authorized return, also to a repeat. |
| `POST /admin-api/v1/metal/machines/{id}/adopt` | `evidence_ref`. Give the engine a new record of a running rental [after the engine lost its database](#when-the-engine-or-the-portal-lost-its-database). `202`. |
| `GET /admin-api/v1/metal/stock` | List rental-configured machines for this site, including their class, stock state, and reason when present. Uses the Admin API's `marker` and `limit` pagination. `engine_disagreements` is there while the [records of the engine and the portal differ](#when-the-engine-or-the-portal-lost-its-database). |

Configuration does not make a machine available. Only a verified clean can publish stock. A returning or quarantined rental continues to count against the project limit and retains its holds. After verified cleanup, the return transaction moves the machine back to `available` and releases the lease's address and active holds. The previous assignment remains in the ledger; the next assignment receives a new generation. The Stage A operator routes cannot return a rental to stock, and a retired Stage A machine never comes back. Customers order through [routes of their own](#self-service-for-customers).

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
| `bios_plan` | The BIOS attributes and PCI devices are saved. An [applied BIOS profile](metal-gpu-profiles.md#change-the-bios-of-a-machine) that is no longer in place is written once more and verified (`bios_apply`, `bios_boot`, `bios_verify`). |
| `power_off`, `disconnect`, `publish` | The machine is off, its port VM is deleted, and stock state, agent address and hold change in one transaction. |

The engine state `available` is never used and proves nothing. The erase follows the engine's and the disks' own means; check a sample of the disks of a new model independently.

After `verify`, the portal saves the machine's boot mode, secure boot state and firmware versions as the engine read them. A [return](#return-of-a-rental) compares with these.

**Quarantine.** A difference, a failed state or a step that takes too long ends in `quarantined` with the reason. If the inspection had matched the machine, a power-off request goes out first. If not, no power request is sent, and the reason asks you to check that the machine is off. Then the port VM is closed and deleted. Until Proxmox confirms that, the step is `quarantine_isolate`, the reason is already visible and a release is refused. The agent address stays held. Nothing leaves quarantine by itself.

1. Read the reason. An entry of the node history is at the engine: `baremetal node history get <node uuid> <entry>`.
2. Remove the cause. A disk that is not enrolled must go; an enrolled one must come back. If the hardware changed for good, [correct the record](#a-machine-that-was-repaired-or-cannot-be-repaired). Send the engine settings again if the BMC address or login was wrong.
3. Switch the machine off and call `release-quarantine`.

While a machine is prepared or not isolated, its Proxmox provider cannot be changed or removed.

#### A machine that was repaired or cannot be repaired

Both ways need a machine that no customer has: it was never prepared, or it is quarantined and isolated. While a rental is open on it, authorize the [return](#return-of-a-rental) first. The two routes are there with the ledger alone, also without a site file.

**The hardware changed, or the record has a typing error.** Send the whole identity as you find it at the machine to `PUT /metal/machines/{id}/identity`, then release the machine. The next inspection compares with the new record. The audit log keeps the old one. A disk that you take out of the record is not erased by the portal: erase or destroy it yourself.

- When `data_mac` changed and the engine already has a record of the machine, delete that record before the release: `baremetal node maintenance set <node_uuid>`, then `baremetal node delete <node_uuid>`. The portal makes a new one.
- During a return, `system_id` cannot change. After a preparation, `site` cannot change. Retire the machine and enroll it again.

**The machine never comes back.** `POST /metal/machines/{id}/retire` writes it off for good. It ends the return that waits for it: the lease is `returned`, the address and the project's place are free, and the project can be deleted. The receipt `write_off` says that **no erase was proved**. Erase or destroy the disks yourself and name the record of that in `evidence_ref`. It must be a reference that no other receipt has. The saved BMC login is deleted.

The serials, MAC, switch port and wire VLAN can then be enrolled again. Take the old machine off its switch port first, and delete its record at the engine: the engine accepts a MAC only once.

### Self-service for customers

Set `PROXCLOUD_METAL_ORDER_ENABLED=true` on every API replica to let customers order. It needs a `rental` section in the site file. Then, for each project:

1. Attach the project to the Proxmox provider of the site file, in the region of its `site`. It needs a network there: EVPN isolation, a subnet without DHCP.
2. Approve it with `max_machines` (`PUT /metal/projects/{id}/limit`). Without a limit record every order is refused.
3. Give each class a price ([rules for physical servers](pricing-rate-card.md#rented-physical-servers)). Where projects are billed, a class without a price is neither offered nor sold.

The project's members use the [customer routes](api.md#physical-servers): offers, order, list, power and return. The portal gives an order any machine of the class that is in stock on a qualified node; the live network and the node are checked right before. Then machine, address, project limit and installation are taken in one transaction, or nothing is. Customers never see the machine ID, its serials, wire, switch or node, and no reason that names them: that is in the log of the API. A machine with GPUs is rented only in a [class that names them](metal-gpu-profiles.md#rent-out-machines-with-gpus), it needs an [image with `gpu: true`](#gpu-machines), and its cards count in the project's GPU quota.

**How much runs at one time** is bounded twice. `max_machines` counts every rental of a project until its machine is erased, so a project that orders and cancels waits for the erase. `agentFirst` to `agentLast` bounds the installations, returns and preparations of the whole site: with every address in use an order is refused, takes nothing and can be tried again. Keep that range as small as the number of machines that your engine and network can install at once. Power requests need none of these addresses.

Without the setting nothing new is offered. Customers still see, switch and return what they rent.

### Installation and delivery of a rental

An order holds the machine, its private address and the installation in one transaction. It names a host name, an image slug of the site file and a public SSH key. The project must be approved (`max_machines`), and its network must be on the provider of the site file. Every installation, return and preparation that is under way holds one address of `agentFirst` to `agentLast`: that range limits how many run at the same time.

| `step` | What happens |
| --- | --- |
| `install_enroll` to `install_inspect` | The machine is connected to the service network and inspected as in a preparation. Identity and every disk must match again, and so must recorded GPU cards. |
| `install_provide`, `install_deploy` | At most 30 minutes after that inspection the engine writes the image to the enrolled `root_disk`, with a config drive: host name, SSH key, address, prefix, gateway, `dns` and `wire.mtu`. The engine is told to leave out its first boot. |
| `install_power_off` | The portal sends a power-off of its own. Only the answer of the BMC to that request counts, not the engine's saved state. |
| `install_eject` | The BMC must report every virtual drive empty and the disk as boot device. |
| `install_disconnect` | The port VM on the service network is closed and deleted. Receipt `prepare_handoff`. |
| `install_attach` | A new port VM opens to the project's network, after the checks of an [attach](metal-a.md#attach-and-detach-the-machine) and one more look at the power state. |
| `install_start` | One power-on. |
| `install_first_boot` | Within 10 minutes the wire must carry frames from the leased address and an answer of its gateway. Then receipt `confirm_delivery`, and the charge starts, in one transaction. |
| `install_gpu_check` | Only for a [machine with GPU cards](#gpu-machines), before that receipt: the job waits at most 24 hours for your comparison of every card. |

**What a delivery proves:** the machine started from its disk, and its network path works both ways. The leased address is only on the config drive: the agent has another one, and no other medium was left. It does **not** prove an SSH login or any other access. The image must be a cloud image that reads a `config-2` config drive, as the ConfigDrive source of cloud-init does.

The power answer comes from the BMC through the engine. The portal has no path to a BMC and does not claim one.

When the project is not enabled, the job waits before `install_disconnect`, `install_attach` and `install_start`: the machine is off. In `install_first_boot` and `install_gpu_check` it waits too: the machine stays on and connected, nothing is delivered or charged, and the time of the step starts again when the project is enabled.

#### GPU machines

A first boot says nothing about the cards. For a machine with cards in its [GPU inventory](metal-gpu-profiles.md#records), the delivery and the charge also need the following:

1. **An approved image.** Set `gpu: true` on the image in the [site file](metal-a.md#site-file-wire-and-engine) once you have tested it on this kind of machine. It needs the driver, the diagnostics and, for cards with an NVSwitch, the fabric manager. An order with another image is refused, so give machines with and without cards different classes: a [class with `gpuModel`](metal-gpu-profiles.md#rent-out-machines-with-gpus) takes only the former. A machine in which the agent saw cards that nobody recorded gets no order: it stays `available`, and orders take the next machine of its class until you record its [inventory](metal-gpu-profiles.md#records).
2. **The same cards.** `install_inspect` compares the PCI ID and bus of each card with the inventory. A difference is a quarantine.
3. **Healthy cards after this boot.** When `maintenance` shows `install_gpu_check`, test every card in the installed system under load and record a [comparison](metal-gpu-profiles.md#records). It needs `PROXCLOUD_METAL_PROFILES_ENABLED=true`. The job takes the newest comparison and goes on when every card is `evidence_matches`. If a BIOS profile is applied to the machine, the comparison must name that one.

A comparison from before the step does not count, and neither does a repeat of it. When the project was disabled in this step, record a new one after it is enabled. While a card does not pass, `waiting_for` names it: correct the cause and send a new comparison, or return the rental. A machine that is switched off in this step, or has no passing comparison after 24 hours, is quarantined.

The portal has no login to the installed system, so the image must bring you the results, for example on the serial console. The system is on the project's network in this time and has the customer's key: do the test soon. The portal cannot see a restart from inside the system, so test after the last one. It checks what you recorded and when, not the measurement itself.

**When an installation fails,** the first thing that leaves is a power-off, whatever the engine's record says. An engine that stopped in the middle can hold a wrong record and would switch the machine on. Then the port VMs are closed and deleted, and machine and lease are quarantined. Nothing was charged. The address and the project's place stay held until the [return](#return-of-a-rental) is authorized and you release the machine.

### Power and suspension

`POST /api/v1/project/{id}/baremetal/{server}/power` switches a delivered rental. It is work of the machine job (`switch_...` steps in `maintenance`), so it never runs beside a return or an adoption, and one request ends before the next is taken.

- `off` and `reboot` ask the system to shut down. After at most a minute a hard power-off follows, and the BMC must confirm it.
- `on` waits until the port of the rental was read back open.
- A failed request ends as `switching_failed` with the reason. It changes neither the port nor the lease, and nothing is quarantined.
- Power never changes the charge.

**From the delivery to the return the port controller watches the port of the rental**, as it does for a [Stage A lease](metal-a.md#attach-and-detach-the-machine). A change made in Proxmox closes the port and quarantines the rental. Its charge ends at that moment, and only a return leads on.

**When a project is not enabled any more,** the port closes within a pass and the machine gets one graceful shutdown request, never a hard one. Disks, address and lease stay. When the project is enabled again, the port opens after its checks. Then the portal starts the machine, but only if it was on when the portal asked it to shut down. A machine that its customer had switched off stays off. The engine reads the power about every minute: a customer who shuts the system down from inside less than a minute before the suspension gets a machine that runs again.

### Return of a rental

`POST /metal/leases/{id}/return` records the authorized return; the customer's own return is `DELETE /api/v1/project/{id}/baremetal/{server}` with the name of the server. The charge ends at the `recorded_at` of that receipt, however long the rest takes. It also cancels an installation at any step, and works for a disabled project. A project's deletion is refused while a rental is open: it never counts as a return.

The job starts at once. It starts later, and is tried every minute, while a worker of a Kubernetes cluster still has to be detached, a power request is under way or no agent address is free.

| `step` | What happens |
| --- | --- |
| `return_close` | The machine's port is closed first. |
| `return_shut_down`, `return_power_off` | The system gets a minute to shut down, then comes a hard power-off that the BMC must confirm. |
| `return_isolate` | The port VMs are deleted. Receipt `confirm_isolation`. |
| `return_eject`, `return_undeploy` | Every virtual medium is ejected and the engine ends the installation. |
| `enroll` to `disconnect` | The steps of a [preparation](#prepare-a-machine-for-stock): the same machine and disks, every disk erased, the same disks found again. |
| `publish` | Receipt `return_to_stock` with one erase reference for each disk. In the same transaction the lease ends, its address is free and the machine is `available`. |

After the erase, boot mode, secure boot state and firmware versions must be as before the rental. A difference is a quarantine. The comparison covers what the BMC shows to the engine. It does not see extra BMC accounts, secure boot keys, the contents of a security chip or firmware that hides a change: check those yourself for tenants you do not trust, and close the path from the host to its own BMC.

**Quarantine of a return.** An erase that failed or was cut off, a missing disk, another firmware or an engine that does not know the machine keep every hold. Do the three steps of a [quarantine](#prepare-a-machine-for-stock); `release-quarantine` goes on with the return from its first step. If the machine cannot be repaired, [retire it](#a-machine-that-was-repaired-or-cannot-be-repaired): that ends the return. It also accepts the firmware that the machine has now. If the engine has lost its record of the machine, the release is your word that the machine is off.

### When the engine or the portal lost its database

The portal compares its records with the engine's every minute, and a request leaves only after a comparison that is not older. It holds new requests of **all** machines of the site, also new orders, while one of these is true. `GET /metal/stock` lists them in `engine_disagreements`:

- The engine has no record of a running rental, or a record that does not show it.
- The engine has no record of a machine in stock.
- The engine's record serves an assignment that the portal does not hold, or the engine has a `metal-` node that the portal does not know. The portal's database is then older than the engine's.

Work that the engine already does is followed to its end, and power-offs, isolation and returns up to `return_eject` go on. An engine that does not answer changes nothing.

1. Start the engine with an **empty** database, not with an old backup: it enforces the power state of its records, and an old one can switch a running rental off.
2. Call `adopt` for each running rental. The portal makes a new record from the saved identity and settings, lets the engine read the power state and take over the installation. It sends no power request and lets nothing clean. If this fails, `maintenance` shows `adoption_failed` with the reason and the rental runs on.
3. Call `release-quarantine` for each machine in stock. It is prepared again.
4. After a restore of the portal's own database, bring back a newer backup if you can. Otherwise compare each listed machine with the hardware and correct the record at the engine by hand. Do not delete the record of a machine that somebody uses.

The hold ends by itself when the records agree.

### Try it in a nested lab

You can run all of this without a server. The Redfish emulator of [sushy-tools](https://pypi.org/project/sushy-tools/) shows a libvirt VM as a BMC.

1. Make a UEFI VM with two disks that have serials, one network card and an empty CD drive, on a host with libvirt. Connect the card to a VLAN port of a bridge, and carry that VLAN to the wire bridge of a nested Proxmox VE node.
2. Run `sushy-emulator` with the libvirt driver, a login and a certificate. Put its CA into `bmc-ca/ca.crt` of the [engine package](ironic-packaging.md). The BMC side must reach the emulator, and the emulator the media listener on `8444`.
3. Start the engine package with its three networks, stage the agent files and one cloud image, and write the [site file](metal-a.md#site-file-wire-and-engine) with its `rental` section.
4. [Set up the wire](metal-a.md#set-up-the-wire-on-a-node), qualify the node and publish the port VM template.
5. Enrol the VM. `system_id` is its libvirt UUID. `serial` is the one that the agent reports; set it in the `sysinfo` of the VM. Send the engine settings, then `prepare`, and follow `maintenance` until the machine is `available`.
6. Order, wait for `delivered` and log in with the key. Switch it off and on, disable and enable the project, then return.
7. Repeat with faults: stop the engine during `install_deploy`, stop the API in every step, cut the VM's power in `erase`, and give the VM a third disk. The VM must never run on the project's network before `install_start`, and never get `available` without two erase references. Read power and disks at the host, not at the engine.

A nested lab proves the sequence. It says nothing about a real BMC, a disk's secure erase, or a switch.

**Upgrade:** Drain old API writers before applying this schema migration, even if the Metal routes are disabled. The upgrade preserves existing leases as dedicated assignments, including their generation, revision and holds. Older binaries cannot write the new lease states or recreate the old single-lease index. Do not restart old writers against the migrated database.

## Stage A delivery

**Entry.** Deploy this version on all writers before enabling `PROXCLOUD_METAL_DELIVERY_ENABLED=true` alongside the [Stage A ledger and its engine connection](metal-a.md) (the site file or a gateway). Do not roll back writers while a delivery exists. A gateway still allows only the selected node GET at Ironic API 1.93; allow `instance_uuid` in the projection. First hold the dedicated machine and its private address. While it is `manageable` and off, record a matching Stage A Ironic receipt; the latest such read for the lease must identify the managed node without discrepancy. Record the independent offline handover, including the whole identity and disk list. The external installation must preserve the node UUID and `metal-<machine_id>` name and set `instance_uuid` to the RFC 4122 UUIDv5 of `urn:proxcloud:metal:<lease_id>:<generation>` in the URL namespace. Do not infer the hardware identity from these tags.

**Command.** Operator-only `POST /admin-api/v1/metal/leases/{id}/delivery` takes `project_id`, `machine_id`, `generation`, current `revision`, `node_uuid`, a unique opaque `evidence_ref`, and `step`. Omit `proof` for `request_return` and `report_drift`; otherwise include `proof.identity` matching the entire enrolled identity. References identify independently collected evidence, never raw credentials, commands or operator notes.

| Step | Required evidence and engine observation | Durable result |
| --- | --- | --- |
| `prepare_handoff` | `power_off_ref` from an independent power observation; `isolation_ref` proves forwarding closed and previous path gone; `wire_policy_ref` verifies the wire, live **and pending** destination, rule, policy and generation. The assigned node must report `active`, off and idle. | `awaiting_boot_proof`. The machine can be attached now. Not permission to request power. |
| `confirm_delivery` | Independent `boot_access_ref` for disk boot, address, gateway and customer access; `wire_policy_ref` for the customer-only path; `ip` and `gateway` equal the held binding. Same assigned node reports `active`, on and idle. | `delivered` once. `active` alone never delivers. |
| `report_drift` | `evidence_ref` for an operator incident (for example an uncertain port mapping or stale isolation proof); omit `proof`. Requires the current revision and exact adopted assignment, not Ironic or IPAM availability. | `operator_reported_drift` quarantines the lease. Before return, no delivery can follow; after authorized return, the phase is `return_held`, even if isolation was previously recorded. A new `confirm_isolation` is required before retirement. The port of the lease is closed; no address is released. |
| `request_return` | `evidence_ref` records the authorized return; omit `proof`. May also cancel before delivery or request return from quarantine. No engine or IPAM availability required; disabled projects can return, and so can a machine with an open worker intent. Its `recorded_at` is the end of your charge. | `return_held`. No further delivery; the port of the lease is closed, address and assignment stay held. |
| `confirm_isolation` | Fresh independent `power_off_ref`, `isolation_ref`, `wire_policy_ref` for the disconnected old path. Same assigned node reports `active`, off and idle. | `isolated`. Refused while a port of the lease is not confirmed closed. No cleaning command is sent. |
| `retire_delivery` | Fresh off/isolation/wire proof, `baseline_ref` for the restored hardware/firmware/media/credentials baseline, `sanitization_refs` for **every** enrolled disk serial after independently verified full-device sanitization. Same mapped node must now report `manageable`, explicitly unassigned, off and idle. | `permanently_retired`; delete the port VM, then release only this lease's exact IPAM row in the transaction. **Never** returns the machine to stock. |

Read `delivery.phase` and `delivery.outcome` in the returned receipt, not the HTTP status. `201` means a checkpoint was recorded. A missing or inconsistent engine observation quarantines the lease; after an authorized return the last return checkpoint is retained. Correct the discrepancy and submit fresh proof at the new revision. A mismatched assignment, local hold or request is refused without overwriting evidence. A failed initial node mapping has no automated rebind: keep the assignment quarantined rather than guess a replacement. No timers release anything.

A drift report freezes portal decisions and closes the port of the lease within the next pass. It does not verify an incident or repair a lost IPAM record, and it cannot close a wire that the portal did not open. Read the port until it is confirmed closed, or isolate the wire at the switch, and investigate through the site's independent process. When the portal itself finds a changed port, it records the same step with the outcome `port_fault`. An existing worker intent stays held. It does not block `request_return`, but `confirm_isolation` and `retire_delivery` wait for its cancellation, which stays possible after the return was authorized. Do not use never-joined cancellation as a shortcut for a quarantined machine. If a concurrent decision commits first, the stale report is refused: reread the lease before reporting again. A report cannot undo a completed retirement.

Exact retries return the original receipt (`200`), including after a lost response or later steps. Changed input at the same revision conflicts. The read and commit recheck the lease, machine, site, phase, project status where required, and IP ownership. Read all receipts at `/leases/{id}/receipts`; the most recent `delivery` receipt gives the workflow phase. `lease.state` remains the Stage A hold state, not a delivery indicator. Once managed, the Stage A transition and readback writers cannot bypass this workflow, even if the delivery flag is turned off. Re-enable the same site to continue. The portal does not authenticate the contents of externally referenced reports and does not bill a Stage A lease. A rental never takes these routes. Restore or loss of physical evidence requires manual reconciliation; do not use an engine read as proof of safe reuse.
