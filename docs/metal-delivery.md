# Metal: delivery and return

There are two ways to hand over a physical server:

- **Rental:** with a `rental` section in the site file the portal does all of it through the install engine: [stock](#rental-stock-setup), [installation and delivery](#installation-and-delivery-of-a-rental), [power and suspension](#power-and-suspension), [return and erase](#return-of-a-rental). Customers of approved projects can [do this themselves](#self-service-for-customers).
- **[Stage A delivery](#stage-a-delivery):** you install the server yourself and connect it with the [port of its lease](metal-a.md#attach-and-detach-the-machine). The portal owns the assignment, the address hold, the delivery and return checkpoints and that port. It does not install an image.

Do not enable either on unqualified hardware. Turning it on is not evidence that the site's wire, power-off guard, image, disks or independent probes are qualified.

## Rental stock setup

With the Metal ledger enabled and a `rental` section in the [site file](metal-a.md#site-file-wire-and-engine), the following routes use the existing operator-only Admin API. A signed-in operator finds them on the console page [Physical servers](metal-a.md#operator-console):

| Route | Request and result |
| --- | --- |
| `GET /admin-api/v1/metal/projects` | The projects with a limit: `project_id`, `max_machines`, `rentals`, the rentals that count against it now, and `iso`, whether it may [install its own ISO](metal-iso.md). Pages like the stock. |
| `GET /admin-api/v1/metal/site` | The site file as the API read it, of the engine only its `url`. It needs only a site file, no `rental` section. If `hosts` is configured, only the ISO file name is shown. |
| `PUT /admin-api/v1/metal/machines/{id}/engine` | Set `class` (a slug from the site file), `bmc_address` (the Redfish HTTPS origin), `bmc_username`, `bmc_password`, and `root_disk` (an enrolled disk serial). The machine must be enrolled and not yet prepared or assigned, or quarantined and isolated: a wrong address or login is corrected this way. For a rented machine, [only the BMC address and login](#when-the-bmc-login-or-address-of-a-rented-machine-changes) can change. The response omits the BMC login and address. |
| `PUT /admin-api/v1/metal/projects/{id}/limit` | Set `max_machines` to a nonnegative integer. No limit record means the project is not approved for rentals. Zero blocks new rentals; lowering a limit never cancels existing rentals. Optional `iso`: `true` allows [installations from the customer's own ISO](metal-iso.md); left out, it stays as it is. Stage A's single dedicated assignment is separate. |
| `POST /admin-api/v1/metal/machines/{id}/prepare` | No body. [Prepare the machine](#prepare-a-machine-for-stock). `202` with the work under way, also to a repeat. |
| `GET /admin-api/v1/metal/machines/{id}/maintenance` | The newest preparation of the machine: `step`, `since`, `waiting_for`, the `reason` of a quarantine, and the proof for each disk. |
| `POST /admin-api/v1/metal/machines/{id}/release-quarantine` | `evidence_ref`, the identifier of your finding. The machine goes through every step again. Also takes an `available` machine out of stock and prepares it again. `202`. |
| `PUT /admin-api/v1/metal/machines/{id}/identity` | The whole `identity` and a `qualification_ref`, as for the enrollment, and `root_disk` when the old one is not among the disks. [Correct the record](#a-machine-that-was-repaired-or-cannot-be-repaired) of a machine that was never prepared, or is quarantined and isolated. |
| `POST /admin-api/v1/metal/machines/{id}/retire` | `evidence_ref`. [Write the machine off](#a-machine-that-was-repaired-or-cannot-be-repaired), under the same conditions. `200` with the machine, also to a repeat. |
| `POST /admin-api/v1/metal/leases/{id}/return` | `project_id` and `evidence_ref`. [Return a rental](#return-of-a-rental), delivered or not. `202` with the receipt of the first authorized return, also to a repeat. |
| `POST /admin-api/v1/metal/leases/{id}/restore` | `project_id` and `evidence_ref`. Give a rental back to its customer [after a port fault](#after-a-port-fault), with its disks and address. `202` with the receipt, also to a repeat. Each fault needs a new `evidence_ref`. |
| `POST /admin-api/v1/metal/machines/{id}/adopt` | `evidence_ref`. Give the engine a new record of a running rental [after the engine lost its database](#when-the-engine-or-the-portal-lost-its-database). `202`. |
| `GET`, `POST /admin-api/v1/metal/fence` | Compare after a restore of a database, and with `evidence_ref` [open Metal again](#when-the-engine-or-the-portal-lost-its-database). Also there without a `rental` section. |
| `GET /admin-api/v1/metal/stock` | List rental-configured machines for this site, including their class, stock state, and reason when present. Uses the Admin API's `marker` and `limit` pagination. `engine_disagreements` is there while the [records of the engine and the portal differ](#when-the-engine-or-the-portal-lost-its-database). |

Configuration does not make a machine available. Only a verified clean can publish stock. A returning or quarantined rental continues to count against the project limit and retains its holds. After verified cleanup, the return transaction moves the machine back to `available` and releases the lease's address and active holds. The previous assignment remains in the ledger; the next assignment receives a new generation. The Stage A operator routes cannot return a rental to stock, and a retired Stage A machine never comes back. Customers order through [routes of their own](#self-service-for-customers).

### Prepare a machine for stock

`prepare` inspects an enrolled machine through the engine, erases **every disk** and makes it `available`. Before you call it:

- Set up and [qualify the Proxmox node](metal-a.md#qualify-a-node). Publish the [port VM template](metal-a.md#stage-a-port-vm-requirements) on it.
- Send the engine settings. `system_id` in the enrolled identity is the last part of the machine's Redfish path: `System.Embedded.1` means `/redfish/v1/Systems/System.Embedded.1`. `serial` and `disk_serials` must read as the install agent reports them.
- Switch the machine off. The portal waits for it and does not switch it off itself, because at that time nothing proves that the BMC belongs to this machine. The engine reads the power every two minutes.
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

**A machine that hangs in its start after a BIOS change.** The engine ends the change only when the machine has started again. Until then its node stays in `clean wait`, takes no power request and only notes an abort, also when the machine is off. The reason of the quarantine then says that the engine is still in a clean step. Look at the machine's screen. If it gets past its start, release it. If not, switch it off by hand, delete the engine's record (`baremetal node maintenance set <node_uuid>`, then `baremetal node delete <node_uuid>`), correct the BIOS at the machine and release it: the portal makes a new record. This way follows the engine's source and is not tested on hardware.

While a machine is prepared or not isolated, its Proxmox provider cannot be changed or removed.

#### A machine that was repaired or cannot be repaired

Both ways need a machine that no customer has: it was never prepared, or it is quarantined and isolated. While a rental is open on it, authorize the [return](#return-of-a-rental) first. The two routes are there with the ledger alone, also without a site file. After a restore of a database they answer `409` until [Metal is open again](#when-the-engine-or-the-portal-lost-its-database).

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

A project can also be allowed to [install from its own unattended ISO](metal-iso.md).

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

An order for the customer's own ISO waits for the ISO first and has [other steps](metal-iso.md#steps-of-the-job) after `install_inspect`.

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

**When an installation fails,** the first thing that leaves is a power-off, whatever the engine's record says. An engine that stopped in the middle can hold a wrong record. Then the port VMs are closed and deleted, and machine and lease are quarantined. Nothing was charged. The address and the project's place stay held until the [return](#return-of-a-rental) is authorized and you release the machine.

### Power and suspension

`POST /api/v1/project/{id}/baremetal/{server}/power` switches a delivered rental. It is work of the machine job (`switch_...` steps in `maintenance`), so it never runs beside a return or an adoption, and one request ends before the next is taken.

- `off` and `reboot` ask the system to shut down. After at most a minute a hard power-off follows, and the BMC must confirm it.
- `on` waits until the port of the rental was read back open.
- A failed request ends as `switching_failed` with the reason. It changes neither the port nor the lease, and nothing is quarantined.
- Power never changes the charge.
- The engine never switches a server by itself. One that is shut down from inside, or that loses its power, stays off until its customer or its own BIOS setting starts it. The portal shows that within about two minutes. This needs version `0.1.1` of the [engine package](ironic-packaging.md#qualification-and-lifecycle).

**From the delivery to the return the port controller watches the port of the rental**, as it does for a [Stage A lease](metal-a.md#attach-and-detach-the-machine). A change made in Proxmox closes the port and quarantines the rental. Its charge ends at that moment. A return leads on, or [the way back](#after-a-port-fault). A port VM that only stopped is no such change: see [when a Proxmox node restarts](#when-a-proxmox-node-restarts).

**When a project is not enabled any more,** the port closes within a pass and the machine gets one graceful shutdown request, never a hard one. Disks, address and lease stay. When the project is enabled again, the port opens after its checks. Then the portal starts the machine, but only if it was on when the portal asked it to shut down. A machine that its customer had switched off stays off. The engine reads the power every two minutes: a customer who shuts the system down from inside less than two minutes before the suspension gets a machine that runs again.

### When the BMC login or address of a rented machine changes

Send the engine settings again with the new address or login, and the same class and system disk. The portal saves them and gives them to the engine at once, so the next power request or return uses them. Nothing happens to the machine.

- It works while a customer has the machine and no job of the portal works on it, and while its return is quarantined and isolated. During an installation or another job it is a `409`: wait until that has ended.
- The address must be that of the same machine: power requests go there before anything can compare the hardware. An address that another machine has with the same system ID is refused.
- A `409` that says **the login is saved** means that the engine did not take it. Send the settings again.

A return that went to quarantine because of an old login goes on after that: call `release-quarantine`. The disks are then erased as in every return.

### When a Proxmox node restarts

The physical servers keep running, but their network goes through the port VMs of that node. A restart or a power cut stops all of them, and they do not start by themselves. For each delivered rental the portal does the following:

1. While the node or Proxmox does not answer, it changes nothing and tries again every 30 seconds. The customer sees the state `network_down`, and `GET /metal/leases/{id}/port` has `network_down: true` with the reason in `check_error`. This has no time limit. It is no quarantine, and the charge goes on.
2. When the node is back, it compares the port VM with its record: VM ID, name, tags, disks, both network cards with MAC, VNet, wire bridge and VLAN, the firewall options and rules. A difference is a port fault: the port closes, the rental is quarantined and its charge ends.
3. If all of it is as recorded, it takes the links down, starts the port VM, makes all checks of an [attach](metal-a.md#attach-and-detach-the-machine) again and opens the port. The API log says `Metal port VM was stopped or started again`.

The same happens when somebody stops or restarts a port VM by hand. If a check refuses to open the port, the rental stays `network_down` with the reason in `check_error`, and the portal tries again after five minutes.

A restart ends the [qualification of the node](metal-a.md#qualify-a-node), so nothing new starts there until you have tested it again. Rentals that were delivered before do not wait for that, because the wire guard loads its rule at every start of the node or keeps the wire down. If something else changed as well, for example the Proxmox packages, they do wait: test the node and qualify it again.

A machine that is [bound to a Kubernetes cluster](metal-worker.md#bind-the-machine) gets its port back in the same way until its detach has ended, with the firewall rules of the binding. Any other port of [Stage A](#stage-a-delivery) keeps the [strict rule](metal-a.md#what-a-fault-means): a stopped port VM is a fault.

### After a port fault

Find out first who changed the port, and why. If the customer can go on with the server, call `POST /metal/leases/{id}/restore`. It works only for a delivered rental that a port fault has quarantined, before its return. The project must be enabled. Each fault needs its own `evidence_ref`: one that is already in a receipt is refused with `409`. The portal checks the following, and a refusal is `409` with the reason:

- The engine still shows this installation on this machine.
- The port is closed, the address is still held, and a new port may open: node, network and isolation rules as for an attach.

Then it deletes the old port VM, which holds nothing of the customer. In one transaction it records `restore_delivery` with your evidence, sets the rental back to delivered and starts a new charge. The time in quarantine is not charged. Within a minute or so a new port VM opens the network. The portal sends no power request and touches no disk. If the old port VM cannot be deleted, the answer names [what to repair](metal-a.md#when-an-operation-is-refused).

### Return of a rental

`POST /metal/leases/{id}/return` records the authorized return; the customer's own return is `DELETE /api/v1/project/{id}/baremetal/{server}` with the name of the server. The charge ends at the `recorded_at` of that receipt, or has already ended with the port fault that quarantined the rental before, however long the rest takes. It also cancels an installation at any step, and works for a disabled project. A project's deletion is refused while a rental is open: it never counts as a return.

The job starts at once. It starts later, and is tried every minute, while a worker of a Kubernetes cluster still has to be detached, a power request is under way or no agent address is free.

| `step` | What happens |
| --- | --- |
| `return_close` | The machine's port is closed first. |
| `return_shut_down`, `return_power_off` | The system gets a minute to shut down, then comes a hard power-off that the BMC must confirm. After a cancelled [installation from an ISO](metal-iso.md) the first step waits until the engine has stopped copying the file, at most 2 hours. |
| `return_isolate` | The port VMs are deleted. Receipt `confirm_isolation`. |
| `return_eject`, `return_undeploy` | Every virtual medium is ejected and the engine ends the installation. |
| `enroll` to `disconnect` | The steps of a [preparation](#prepare-a-machine-for-stock): the same machine and disks, every disk erased, the same disks found again. |
| `publish` | Receipt `return_to_stock` with one erase reference for each disk. In the same transaction the lease ends, its address is free and the machine is `available`. |

After the erase, boot mode, secure boot state and firmware versions must be as before the rental. A difference is a quarantine. The comparison covers what the BMC shows to the engine. It does not see extra BMC accounts, secure boot keys, the contents of a security chip or firmware that hides a change: check those yourself for tenants you do not trust, and close the path from the host to its own BMC.

**Quarantine of a return.** An erase that failed or was cut off, a missing disk, another firmware or an engine that does not know the machine keep every hold. Do the three steps of a [quarantine](#prepare-a-machine-for-stock); `release-quarantine` goes on with the return from its first step. If the machine cannot be repaired, [retire it](#a-machine-that-was-repaired-or-cannot-be-repaired): that ends the return. It also accepts the firmware that the machine has now. If the engine has lost its record of the machine, the release is your word that the machine is off.

### When the engine or the portal lost its database

After a restore of either database its records are old. A saved step of a job could then switch off, erase or disconnect a machine that a customer uses. So the portal closes Metal for changes by itself. While it is closed:

- No job step runs, also none of a power request or a suspension. No port VM is opened, closed or deleted, no worker is [bound to a cluster](metal-worker.md#bind-the-machine), and no request leaves for the engine. Work that the engine or a BMC already does goes on there. Only an `adopt` that you ask for now runs.
- New orders and power requests are refused. A return is recorded at once and its charge ends then; the machine follows later.
- The ledger takes your corrections: `return`, `release-quarantine`, `adopt`, attach, detach and the Stage A steps. What they start waits.
- A [correction of an identity and a write-off](#a-machine-that-was-repaired-or-cannot-be-repaired) are refused with `409`: the ledger can be older than the machine.
- Rentals are not charged. After you open it again, the time is charged back to the start of the current billing month (UTC), not further. Open it before the month ends. Otherwise the uncharged hours of the old month, also those of rentals returned meanwhile, stay uncharged, and you have to add them by hand.

**What closes it.** The portal and the engine keep the same mark, which the portal replaces about every minute. After a restore of one side the marks differ, or the engine has none. A restore to a moment within the last two or three minutes is not noticed, nor is one that sets both databases back to the same moment: Metal stays open then, and saved work goes on as soon as the API runs with its maintenance jobs. The engine is asked on a site with a `rental` or a `hosts` section while the [maintenance jobs](jobs-scheduling.md#maintenance-jobs) are on. Otherwise the portal only sees that its PostgreSQL server or its timeline is another one, and a failover of a highly available database closes it, too. The API log has the error line `Metal is closed for changes`.

**Before you start the API on a restored database,** switch the maintenance jobs off for every replica (`PROXCLOUD_JOBS_MAINTENANCE_ENABLED=false`), and stop the timer of `make servers` if the site has [new Proxmox servers](metal-hosts.md#after-a-restored-database). No saved work on machines and ports runs then. Read `work` and `port_differences` in the comparison below, and check each machine that they name. If work would hit a machine that is in use, disconnect its BMC from the network of the engine. Only then switch the jobs on again and compare once more, now with the engine. If `closed` is `false` after that, there is nothing to open.

After a start of the API with these jobs the marks are compared before the first change. If the engine does not answer then, job steps and port passes wait until it does, and rentals are not charged. An engine that stops answering later does not hold back the ports.

**Compare.** `GET /admin-api/v1/metal/fence` reads the engine and Proxmox now and changes nothing there:

| Field | Meaning |
| --- | --- |
| `closed`, `closed_at`, `reason` | Whether it is closed, and what was seen |
| `engine_disagreements` | Differences between the records of the engine and the portal. It cannot be opened while there is one. Always empty while the maintenance jobs are off, because the engine is not asked: do not open it then |
| `port_differences` | Ports that are not as the ledger has them, port VMs that no record names, and recorded ones that are gone |
| `work` | The jobs that go on when you open it, with their step. If it is not closed, they go on while the maintenance jobs are on |

1. If the portal's database was restored, bring back a newer backup if you can. That is the only way to get lost orders and returns back.
2. If the engine lost its database, start it with an **empty** one, not with an old backup: its records can show installations and work that have ended since. Version `0.1.0` of the engine package also switches each machine to the power state of its record, so an old one can switch a running rental off.
3. Settle each line of `engine_disagreements`:
   - *No record of a running rental:* call `adopt` for the machine. The portal makes a new record from the saved identity and settings, lets the engine read the power state and take over the installation. It sends no power request and lets nothing clean. If this fails, `maintenance` shows `adoption_failed` with the reason and the rental runs on.
   - *No record of stock:* call `release-quarantine` for the machine. It is prepared again.
   - *The portal has a rental that the engine does not show:* if the hardware confirms that it was returned, record the `return` again.
   - *Installed and running, but the portal is still installing it:* its job would switch the machine off. Only you can decide that. Agree on it with the customer and switch the machine off, or bring back a newer backup.
   - *An assignment or a machine that the portal does not know:* compare the hardware and correct the record at the engine by hand. Do not delete the record of a machine that somebody uses.
4. Read `port_differences` and `work`. A `switch_...` step is a power request from before the closing. It is carried out after the opening, also when the customer has changed their mind since: agree on it with them. Work with a `machine_id` from `GET /metal/hosts` is that of a new Proxmox server, and can install it or switch it off: [check that server first](metal-hosts.md#after-a-restored-database). After the opening a Stage A port goes to what the ledger wants, and a port that was changed is closed and its lease quarantined. If a machine must stay connected, record the `attach` first.
5. `POST /admin-api/v1/metal/fence` with `evidence_ref`, the identifier of your finding. It answers `409` with the reason while the engine disagrees, or does not answer. Else everything that waited goes on, and the answer is the comparison. A repeat changes nothing.

Do not run a second portal on a copy of the database with the maintenance jobs on. It closes itself, and if you open it there, the first portal closes.

**Records that differ without a restore,** for example because somebody deleted a node at the engine: the portal compares its records with the engine's every minute, and a request leaves only after a comparison that is not older. While there is a difference it holds new requests of **all** machines of the site, also new orders. `GET /metal/stock` lists the differences in `engine_disagreements`. Power-offs, isolation and returns up to `return_eject` go on, and this hold ends by itself when the records agree. An engine that does not answer changes nothing.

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
| `request_return` | `evidence_ref` records the authorized return; omit `proof`. May also cancel before delivery or request return from quarantine. No engine or IPAM availability required; disabled projects can return, and so can a machine with an open worker intent, unless it is an `active` node of a cluster: [detach](metal-worker.md#detach-the-machine) it first (`409`). Its `recorded_at` is the end of your charge. | `return_held`. No further delivery; the port of the lease is closed, address and assignment stay held. |
| `confirm_isolation` | Fresh independent `power_off_ref`, `isolation_ref`, `wire_policy_ref` for the disconnected old path. Same assigned node reports `active`, off and idle. | `isolated`. Refused while a port of the lease is not confirmed closed. No cleaning command is sent. |
| `retire_delivery` | Fresh off/isolation/wire proof, `baseline_ref` for the restored hardware/firmware/media/credentials baseline, `sanitization_refs` for **every** enrolled disk serial after independently verified full-device sanitization. Same mapped node must now report `manageable`, explicitly unassigned, off and idle. | `permanently_retired`; delete the port VM, then release only this lease's exact IPAM row in the transaction. **Never** returns the machine to stock. |

Read `delivery.phase` and `delivery.outcome` in the returned receipt, not the HTTP status. `201` means a checkpoint was recorded. A missing or inconsistent engine observation quarantines the lease; after an authorized return the last return checkpoint is retained. Correct the discrepancy and submit fresh proof at the new revision. A mismatched assignment, local hold or request is refused without overwriting evidence. A failed initial node mapping has no automated rebind: keep the assignment quarantined rather than guess a replacement. No timers release anything.

A drift report freezes portal decisions and closes the port of the lease within the next pass. It does not verify an incident or repair a lost IPAM record, and it cannot close a wire that the portal did not open. Read the port until it is confirmed closed, or isolate the wire at the switch, and investigate through the site's independent process. When the portal itself finds a changed port, it records the same step with the outcome `port_fault`. An existing worker intent stays held. A planning hold does not block `request_return`, but `confirm_isolation` and `retire_delivery` wait for its cancellation, which stays possible after the return was authorized. A bound machine must be [detached](metal-worker.md#detach-the-machine) instead, with `force` when its port is already closed. Do not use never-joined cancellation as a shortcut for a quarantined machine. If a concurrent decision commits first, the stale report is refused: reread the lease before reporting again. A report cannot undo a completed retirement.

Exact retries return the original receipt (`200`), including after a lost response or later steps. Changed input at the same revision conflicts. The read and commit recheck the lease, machine, site, phase, project status where required, and IP ownership. Read all receipts at `/leases/{id}/receipts`; the most recent `delivery` receipt gives the workflow phase. `lease.state` remains the Stage A hold state, not a delivery indicator. Once managed, the Stage A transition and readback writers cannot bypass this workflow, even if the delivery flag is turned off. Re-enable the same site to continue. The portal does not authenticate the contents of externally referenced reports and does not bill a Stage A lease. A rental never takes these routes. After a restore of the portal's database [compare and open Metal again](#when-the-engine-or-the-portal-lost-its-database). Loss of physical evidence requires manual reconciliation; do not use an engine read as proof of safe reuse.
