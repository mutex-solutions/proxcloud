# Metal hardware inventory and BIOS profiles

The portal reads the BIOS attributes and the PCI devices of a rental machine while it [prepares it for stock](metal-delivery.md#prepare-a-machine-for-stock). An operator can then [apply a profile](#change-the-bios-of-a-machine): a recorded, versioned list of the machine's own attribute names and values. There are no built-in profiles and no recommended values, and the portal never chooses one. It never resets a BIOS to factory defaults and never writes firmware. A profile or a matching comparison is not a speed or qualification certificate.

Roll out this version on all writers before setting `PROXCLOUD_METAL_PROFILES_ENABLED=true` with `PROXCLOUD_METAL_A_ENABLED=true`. The paths are operator-only under `/admin-api/v1/metal`. The records need no install engine; the `bios` paths need the [`rental` section and engine of the site file](metal-a.md#site-file-wire-and-engine). Turning off the profile routes does **not** change what is recorded: orders still read it. Do not roll back writers to a version that ignores known card counts.

## Records

1. **Capture inventory before reservation.** `POST /machines/{id}/gpu-inventory` with the complete enrolled `identity`, an opaque `evidence_ref` for the as-found snapshot, `platform` (`manufacturer`, `model`, `bios_version`, `bmc_version`, `cpu_generation`, `sockets`), and `cards`. Each card has `serial`, `model`, lowercase `pci_id` and full `bus` domain:bus:slot.function, `numa` index and `firmware`. `cards: []` explicitly attests no cards; missing or null is unknown. Card serials are unique across these machines; bus addresses are unique within a machine. Include `bios_interface` (`redfish`, `ipmi`, `none`, `unknown`); where available, `registry_ref`, explicit `no_pending_changes`, and `attributes` keyed by the vendor attribute, each with `current`, optional `pending` and enumerated `allowed` values. Use canonical non-secret identifiers; retain full reports outside the portal. Snapshot and assignment serialize on the same machine row. A changed snapshot, or a first capture while the machine is assigned, is refused. For a rental machine, start from the [draft](#what-the-portal-reads): a snapshot that contradicts it is refused.
2. **Register a versioned candidate.** `POST /gpu-profiles` with `name`, positive integer `version`, the exact `platform`, `role` (`single_node_inference`, `multi_node_training`, `gpu_storage`, or `cpu_only` for a machine without cards, which leaves out every card and link field and sets `fabric_required: false`), `card_model`, `card_count`, `pci_id`, card `firmware`, design `link_generation` and `link_width`, explicit `fabric_required`, desired `settings` by attribute name (at most 512; values are written as text, `true` and `false` for switches), `baseline_ref` and `recovery_ref`. These references are operator reports, not measurements taken by the portal. Use a new version for any change. This slice describes homogeneous card models only.
3. **Compare the cards.** `POST /machines/{id}/gpu-comparisons` with the chosen profile `name`, `version`, workload `role`, exact `inventory_ref`, unique `evidence_ref`, and `cards`. Supply one check per physical card: `serial`, `bus`, under-load `loaded_generation`, `loaded_width`, `diagnostics` (`passed`, `failed`, `skipped`), `throttling` (`none`, `present`, `unknown`), `fabric` (`registered`, `failed`, `not_applicable`) and a distinct per-card `evidence_ref`. No wildcard, mixed-model shortcut or automatic fallback. A different BIOS/firmware or CPU generation, stale inventory reference, pending or unknown changes, missing registry, unsupported value, unaccounted card, reduced link, throttle, failed diagnostic or fabric check cannot yield a matching result. The BIOS version is the one of the [last reading](#what-the-portal-reads), if there is one. When platform and cards are those of the profile, every card gets its own result, also if the BIOS cannot be compared. A compatible comparison returns the current and profile values and individual card results. `settings_differ` is a report; nothing is written.
4. **Read the receipt.** `GET /machines/{id}/gpu-inventory`, `GET /gpu-profiles/{name}/{version}` and `GET /machines/{id}/gpu-comparisons/{ref}` return immutable records with operator and time. A first POST returns `201`; exact canonical replay returns the original receipt (`200`), changed data at the same key conflicts. A successful HTTP response can record a mismatch. `profile_evidence_matches` means the supplied checks matched the named version, not that a workload was benchmarked or the hardware is safe to rent. A rental of a machine with cards is delivered only after a comparison [recorded after its first boot](metal-delivery.md#gpu-machines) in which every card is `evidence_matches`.

## What the portal reads

`GET /machines/{id}/bios` shows what the last preparation or change found:

| Field | Meaning |
| --- | --- |
| `hardware` | From the install agent: manufacturer, model, BIOS version, CPU model, sockets, and each accelerator or display controller with `pci_id`, `bus` and `numa`. Characters that an inventory does not allow become `-`: `Example Inc.` is `Example-Inc.`. The graphics of common BMCs are left out. `display: true` marks a controller that may be the graphics of the board itself; leave it out of the inventory if it is. |
| `inventory` | `recorded`, or `needs_operator_data`. The agent does not know the serial and firmware of a card, the BMC version or the CPU generation. Add them to the draft and send it as the `gpu-inventory`. |
| `attributes`, `read_at` | Every BIOS attribute with its value and what the maker's registry allows. Passwords are never read. Empty when the BMC has no BIOS resource in Redfish. |
| `as_found` | The attributes before the portal's first change. It is never overwritten. |
| `profile` | The profile that the machine is kept at. |
| `changes` | The last ten changes: who, `evidence_ref`, the `settings` written, all attributes `before` and `after`, and `verified_at`. Without `verified_at` the change is under way or failed. |

When the agent finds no card at all, the portal records the inventory with `cards: []` itself. This needs `pci-devices` in the agent's collectors, which the [engine package](ironic-packaging.md) sets. Without it the cards are unknown, not zero, and no profile can be applied.

## Change the BIOS of a machine

The machine must be `available` and in no rental, its Proxmox node qualified, and its inventory recorded.

1. **Look at the difference.** `POST /machines/{id}/bios` with `profile` and `version`. `200` with `differences`: the current and the wanted value of each attribute. Nothing is written.
2. **Confirm.** The same request with `confirm: true` and an `evidence_ref`. `202` with the work under way, also to a repeat. The machine leaves stock.
3. **Follow it** at `GET /machines/{id}/maintenance`. The disks stay erased and are compared twice.

| `step` | What happens |
| --- | --- |
| `bios_enroll` to `bios_inspect` | As in a preparation: the machine is found again behind its BMC, with the same disks. |
| `bios_plan` | The engine reads the BIOS again and the difference is computed again. |
| `bios_apply` | One clean step writes the differing attributes only and restarts the machine. After 45 minutes the step counts as failed. |
| `bios_boot` | The agent starts once more and finds the machine and its disks. |
| `bios_verify` | Every attribute is read back, also those that the profile does not name, and the cards are compared with the inventory. Read-only attributes may differ: they are displays. |

The request is refused with `409` and the reason when the machine is not in stock, when platform, BIOS version or cards are not those of the profile, or when an attribute is missing from the machine's registry, is read-only or does not allow the value.

A failure or any other attribute that moved ends in [quarantine](metal-delivery.md#prepare-a-machine-for-stock); `moved` in the change record names the attributes. Some presets change others: name those in a new version of the profile. The engine does not show changes that wait at the BMC from somebody else. They become active with the same restart and are found by the last step.

**Go back.** `POST /machines/{id}/bios/revert` works the same way, without `profile` and `version`, and writes the `as_found` values. An attribute that the BIOS no longer has, or that is not in its registry, is left out. The profile is then no longer kept. A revert is also accepted for a quarantined machine: it takes the place of the release, with every step and the erase. If the machine does not start or its BMC is gone, use the recovery report of the profile.

**Keep.** Every later preparation compares an applied profile after the erase, writes a difference once and verifies it. Still different means quarantine. A plain release then tries this profile again; use the revert when the machine can no longer take it. A return does the same. Until it has ended, the machine still belongs to the rental and a revert is refused: set the values at the BMC, then release.

A profile whose first change failed is not kept, and a plain release does **not** try it again. It restores the profile that was kept before. Without one it compares nothing: the machine goes back to stock with the BIOS values that it has then, also changed ones. Use the revert to bring back the `as_found` values.

## Rent out machines with GPUs

1. [Record the inventory](#records) of each machine and [prepare it for stock](metal-delivery.md#prepare-a-machine-for-stock). All cards of a machine must be of one model. Write `model` as the quota does: `NVIDIA_H100` and `nvidia-h100` are the same name. Use the name that virtual servers with this card have, or the two are counted apart.
2. Give the class its cards in the [site file](metal-a.md#site-file-wire-and-engine): `"gpuModel": "nvidia-h100", "gpuCount": 8`. To rent out only machines that match a profile, add `"gpuProfile": "<name>", "gpuProfileVersion": 1`.
3. Approve an image for these machines with `gpu: true` in the site file: an order with another image is refused. The server is delivered and charged only after [its cards were checked](metal-delivery.md#gpu-machines).
4. [Price the class](pricing-rate-card.md#rented-physical-servers).
5. Set the project's GPU quota for the model, or for `*`. Without a limit the cards are counted but not limited. The [quota page](gpu-quota-claims.md) says when they count.

An order gets a machine of the class only when all of this is true. Otherwise the class is not `available`, and the reason is in the records:

| Class | Machine |
| --- | --- |
| Without GPUs | No recorded card. If the last preparation saw a card (`hardware.cards`), the machine needs an inventory first: `cards: []` when it is only the graphics of the board (`display: true`). |
| With GPUs | The inventory has exactly `gpuCount` cards, all of `gpuModel`. If the last preparation listed the cards, each recorded one was at its place: compare `GET /machines/{id}/bios` with the inventory. |
| With `gpuProfile` | The newest comparison of the machine with this profile and version is `profile_evidence_matches`. `settings_differ` is enough once the portal has [applied this profile](#change-the-bios-of-a-machine) and keeps it. A machine that is kept at another profile is not taken. |

A change of these fields in the site file counts for new orders. What is rented keeps the cards of its machine, in the quota and on the bill.

**Operator leases and workers.** An operator lease (Stage A) of a machine with recorded cards is refused, also with these routes disabled: it has no quota check and no price. An unclassified machine still follows the dedicated CPU-pilot process; an absent record is never proof of zero GPUs. GPU machines are outside the worker pilot; worker admission needs an inventory record with zero cards.

**Limits.** No NIC or fast-network qualification, no workload proof before and after a change, and no kernel settings. A return erases the disks and restores an applied profile; it does not test the cards. A BIOS change checks the start of the agent, not that of an installed system. The inventory cannot be changed, so a machine whose cards were replaced can take no profile any more. Its BIOS version is no part of that: it is read each time. The BMC must offer the BIOS and its attribute registry over Redfish; this was tested against a simulated engine, not yet on real hardware.
