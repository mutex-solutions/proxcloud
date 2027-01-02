# Migration

Use **System > Migration** to copy disks already on a Proxmox import store into a project. Each copy makes one stopped VM. **Go live** hands it to the project. The original files stay on the import store.

You need `admin:service:read` to see the page. To change a copy you also need `admin:service:manage` and `admin:project:update`. The project and network lists use `admin:project:read` and `admin:cloud_resource:read`. If you lack either read permission, enter the corresponding ID instead.

## Before copying

- Keep the original server off. Disable automatic restarts. ProxCloud cannot check the power state of a disk file.
- Check the disk order and firmware. Put all the files on active import storage that the target node can read. Do not change the files while copying.
- Plan for **one private network card** on a network without DHCP. The server cannot have a second card or a public address yet. For incoming traffic, check that the site can provide a public load balancer. Outgoing traffic uses the private network's SNAT or the site's router on a VLAN.

### Optional Linux repair

[Download and verify the published repair CD](https://github.com/mutex-solutions/proxcloud/blob/main/docs/cloud-integration.md#set-up-the-linux-repair-cd). That guide also shows how to mount it with Docker Compose or Helm.

On **System > Cloud providers**, open the Proxmox provider. On **Connection**, find **Migration repair CD** under **Proxmox resources**. Put the CD on the provider's ISO store (`config.isoStorage`, default `local`). In `config.migration`, set `toolISO` to the file name and `toolISOSHA256` to its 64-digit SHA-256 in hex. Save the block. Save `{}` to skip repair for new copies. Existing copies keep their settings. Do not replace the CD while a copy uses it.

If Proxmox does not list the digest, mount the ISO directory read-only on every API worker at `/var/lib/proxcloud/migration/<serviceId>/<node>/<store>`. For shared storage use `shared` in place of the node.

Repair needs Linux, a clean file system, the first disk as boot disk and one configured network card. If a cloud image has never booted, start it once with one network card, shut it down and export the disk again, or import it as an image instead. Repair does not support Windows. The CD boots without a network card, inspects the guest, sets the disk driver and network, and disables cloud-init. It does not boot the copied system.

## Make a copy

1. Choose **New copy**, an enabled Proxmox provider and an active project attached to it. Enter the node and target VM disk store.
2. Choose **BIOS** or **UEFI**. Enter one volume ID per line, such as `files:import/system.qcow2`. Put the boot disk first. Use 1–16 distinct raw, qcow2 or vmdk files, up to 200 GiB each. Do not list an EFI variables disk. UEFI creates one and holds another 1 GiB of quota.
3. With repair enabled, enter a free IPv4 address in the intended network's static pool, prefix length and gateway. On /28 or larger subnets, the first nine host addresses are reserved. On /29 and /30, any free host address except the gateway works. You may add up to three DNS servers and a lowercase unicast MAC. Leave the MAC blank to generate one. Repair writes the address to the guest but **does not reserve it until Go live**. Changing it requires a new copy.
4. Choose **Start copy**. The copy holds one server and its disk quota. Open the copy to see completed disks, tasks, guest inspection and the repair result. A guest agent marked `firstBoot` needs access to the guest's package sources on first boot.

## Hand over to the project

Open a `ready` copy and choose **Go live**, or select up to 32 ready copies in the list. If the project is suspended or the provider is disabled, re-enable it and choose **Refresh** first. You can still **Cancel** the copy. Give each server an unused name, an active CPU flavor and a private network on that provider in that project. The flavor sets CPU and memory, not disk size.

The picker checks for a static pool on the subnet that matches the repaired guest's address, prefix and gateway. The address must still be free. Without repair, the default subnet needs a static pool. Configure the assigned address in the guest yourself. A zone with DHCP does not qualify, even if the subnet has no DHCP range. After an upgrade, sync the network inventory if a network is missing.

Clear **Start server** to hand over stopped. Choose **Go live**. Each copy has its own result. A conflict reloads the list: review the latest state and reason before trying again. After a refused start, or if Proxmox does not answer before the start or the start request never reached the node, the copy returns to `ready` with the name, flavor and network fixed. Nothing is started later on its own. Choose **Go live** again or **Cancel**.

The VM may already be running in `going-live`. Keep the original off. Server and disk charges start when the portal confirms handover, not while the VM waits in staging. Once `live`, manage the server in its project. To go back, first stop the new server and verify it is off. The original does not contain any writes made on the new server.

## When a copy needs attention

Read the reason and check the task, VM identity, disks and pool in Proxmox. If a start or handover is uncertain, check both pools and keep the original off.

If Proxmox stops answering during a copy, the copy is not lost. It keeps its state, shows the reason and continues with the next answer. If the answer to a request is lost, the portal waits five minutes, then checks the tasks, the VM and the storage. It sends again only what never ran.

A copy whose result is unknown keeps all other copies off its storage, including customer imports. The portal checks it again every hour and settles it once the task has ended. If a volume is left that the VM does not use, the reason names it and the command that removes it. Check that nothing needs the volume, remove it on the node, then choose **Cancel** or wait for the next check.

If a node crash cut off the create of the VM, the rest of it is outside the pool and the portal cannot see it. The reason then names the VM number, the name and the UUID. On the node, compare them with `qm config <number>`. Only if both match, run `qm unlock <number>` and `qm destroy <number>`, then choose **Cancel**. Another VM can have the number by now.

Before you remove a node from the cluster for good, finish or cancel its copies. Without the node, or once Proxmox has deleted the log of the task, the portal cannot prove the result of a copy. It then keeps the storage closed to other copies, on shared storage for the whole cluster. The API log names the copy every hour with `a disk copy without a result keeps other copies off its storage`.

- **Refused pool move after Go live:** re-enable the project and provider if needed. Check the project is attached to the provider and fix the provider's pool permissions. Open the copy and choose **Retry**. The portal checks both pools and the VM again, then finishes handover without starting the VM or copying disks again. The address and quota stay reserved. You cannot cancel at this stage.
- **Uncertain handover:** if the pools, VM identity or configuration disagree, **Retry** is unavailable. Resolve the mismatch before proceeding. Do not downgrade until the handover is confirmed.
- **Failure before `ready`:** **Retry** removes the failed copy and starts a fresh copy. It checks the original file sizes and timestamps and uses the same repair CD digest and network settings. If you re-exported a disk or need different settings, cancel and start a new copy.
- **Cancel**, when available, requests removal of the staged VM, not the source files. Check that another copy exists first. Wait for `cancelled` before reusing the quota or starting over with different settings.
- After seven days in `attention`, cleanup can cancel unfinished copies, but never around a task that may still run. A copy that reached `ready` does not expire.
