# Working with Servers

Servers are the virtual machines at the center of most projects. This guide covers the compute resources that surround them — key pairs and images — and the day-to-day operations you'll run on a machine once it exists. If you've never launched one, start with [Launch Your First Server](/docs/getting-started/first-server).

Everything here lives under the **Compute** group in the sidebar.

## Launching and sizing

Create a server from **Compute → Servers**. To start from a template, choose **From an image** where the form offers a choice. The machine is cloned from an **image** (the operating system to boot), sized by a **flavor** (vCPUs, RAM, optional GPU, and a default root-disk size), attached to one of your project's **networks**, given a **key pair** for SSH login (injected by cloud-init), and protected by one or more **security groups**. Pick a flavor that matches the workload, then set the root-disk size; it can't go below what the image needs. The flavor decides which storage the root disk lives on, and the root disk is deleted with the server. ProxCloud places the server on a host where that storage has room for the root disk; if no host has room, or the image can only be cloned on a host where the flavor's storage isn't available, the create is refused with the reason and nothing is created. Try another flavor or ask your operator. Add data disks after launch from **Storage → Volumes** (see [Block Volumes](/docs/guides/volumes)).

**With a GPU** (from v0.19.0): if your operator offers images with the NVIDIA driver inside, a flavor with an NVIDIA GPU puts them first and picks one as long as you have not picked an image yourself. Any other image works too; the form then says that it has no driver. The driver is NVIDIA's software, and the form links NVIDIA's licence. The driver does not go with every card, which is checked when you press **Create server**. If yours is refused, nothing was made: the page says why and no longer offers these images for that GPU model. Flavors whose GPUs are only for the nodes of Kubernetes clusters are not listed here.

**Network speed.** Where your operator limits it, the form shows the speed of each flavor, and the server's **Overview** tab shows the one that applies. It is the most that each of the server's network cards carries in each direction: a card of 100 Mbps can receive 100 Mbps and send 100 Mbps at the same time. Your other traffic shares it, so a single download may stay a little below the number. Your operator sets the speed, and you cannot change it yourself. A resize can change it, because flavors can have different speeds.

To make a server created from an image reachable from the internet, attach a public IP on its **Network** tab (see [Public IP](#public-ip) below and [Networking](/docs/guides/networks)).

If your operator enables disk imports for the location, choose **From a disk file** to create a Linux server. Upload or link up to 16 self-contained QCOW2 or VMDK files, with the boot disk first. Choose one private network without DHCP and keep the page open while uploading. The import repairs Linux networking and disables cloud-init. Use the original guest login and a load balancer for incoming public traffic. Clear **Start when ready** to receive a stopped server, especially if the source is still running.

## Power actions

A server's page exposes the lifecycle controls:

- **Reboot** — asks the guest OS to restart cleanly. A new server installs updates in its first minutes and does not restart until they are done. If the page says that the server did not respond in time, try again a few minutes later.
- **Stop / Start** — power the server off and on. A stopped server keeps its disks and network attachments.
- From **More actions**: **Rename**, **Resize** (move to another flavor), **Console** for a browser console, **Hard reboot**, and **Delete**.
- **Hard reboot** resets the server without asking the guest, like a reset button: use it when the guest hangs and **Reboot** does nothing. Data the guest had not written to disk is lost. Do not use it in the first minutes of a new server: it can interrupt the updates and leave the system's packages damaged.

There is no console log: Proxmox keeps no record of what a server printed on its serial port, so the product has nothing to show after the fact. Open the console to see what the server prints now.

The **Overview** tab has a panel, **Connect**. It says what applies on your site: the SSH command when the server has a public address; where to attach one when the site offers a public network; and, when the site offers none, that nothing outside your networks can reach the server and how to log in anyway (**Set password**, then the **Serial** console, or SSH from another server on the same network).

The console page has two tabs. **Serial** is a text terminal on the server's serial port, and **Graphical (VNC)** shows its screen. If the server uses its serial port as its display, the page opens on **Serial** and the graphical tab only shows one line saying so.

**Connected** means the serial connection is open, not that the guest has displayed a login prompt. The terminal does not replay earlier output. If you expect a login prompt, click inside the terminal and press **Enter**. If it stays quiet, check **Graphical (VNC)**; not every guest offers a serial login. To move keyboard focus out of the terminal, press **Ctrl+Shift+Space**.

Logging in there needs a password (**More actions → Set password**); a key pair alone is for SSH. When the server is stopped or started again, an open serial session ends: the page says **Disconnected** within about ten seconds and offers **Reconnect**.

Actions the cloud behind your project can't perform are not shown; on Proxmox there is no rescue action. With password login the password is set on the image's default account unless you name a username, which creates that sudo login user instead. The username `root` works too: the server then accepts root's password over SSH, which is exposed to password guessing; a normal user (with sudo) is safer, and the form warns when you pick `root`. The server's **Network** tab lists the addresses the guest reports.

When you're done with a machine, **delete** it so it stops consuming compute and accruing charges. The boot disk goes with the server, and so do all of its backups. By default, data volumes are kept, detached and still billed. The **Also delete this server's volumes** checkbox starts unchecked every time you open the dialog. Copy off anything you want to keep first.

If a request to keep volumes is refused after it starts, ask your operator to check the server's high availability (HA) protection before trying again.

A machine of a [Kubernetes cluster](/docs/guides/kubernetes) is in this list too, with a link to its cluster. It has no **Delete**, **Rebuild**, **Roll back** or **Restore**: the cluster would lose the node and not replace it. On the cluster's page, [replace the machine](/docs/guides/kubernetes#replace-a-node) or lower the count of its node group. While the project is suspended neither is possible: stop the machine, or delete the cluster. A machine of a node group you have removed goes with the next change of the cluster's node groups or its next upgrade; if it is still there after that, contact the operator. A machine whose cluster is gone is deleted here like any other server.

## Key pairs

SSH access is by key pair, managed under **Compute → Key pairs**. Either upload the public half of a key you already hold, or have the portal generate a pair and download the private key. A generated private key is shown once and cannot be retrieved afterward, so save it the moment it appears.

## Images

**Compute → Images** lists the machine images you can boot from — both the templates the operator publishes and any you own. Choose one when launching a server; the image determines the OS and the default login user.

An image with a desktop is used on the **Graphical (VNC)** tab of the server's console. Its sign-in screen asks for a password, not for a key: create the server with a password, or set one afterwards (**More actions → Set password**). As an estimate, plan 2 vCPUs and 4 GiB of memory for a desktop; Xfce is expected to need about 2 GiB.

To save a server as your own image, open the server's **Images** tab and create an image. ProxCloud clones the server into a template that belongs to your project; it appears under **Compute → Images** and can be used to launch new servers. Deleting the image removes the template.

The image is a copy of the server's disk. Accounts, their passwords, the SSH keys in their home directories and the machine ID (`/etc/machine-id`) are copied to every server you create or rebuild from it. The password and key pair you chose when you created the source server are not set again on the new server, but they still work there if they are on the disk. Before you create the image, remove from the server what its copies must not have.

Software that tells machines apart by their machine ID, for example log collection or monitoring agents, sees all these servers as one. On a Linux server with systemd, give each new one its own ID:

```bash
sudo rm -f /etc/machine-id /var/lib/dbus/machine-id && sudo systemd-machine-id-setup && sudo reboot
```

When your operator has set up an import store, **Import image** on the Images page brings in a public cloud image by URL (qcow2 or VMDK, with cloud-init). Downloading and importing can take minutes; the image then appears in the list.

## Keeping the console in sync

The status you see on a server reflects the real state on the Proxmox VE cluster. It is kept current by a state sample about every minute, a full background sync every 15 minutes, every action you take in ProxCloud, and a live refresh when you open a server. A power change made directly in Proxmox shows within about a minute; other changes appear after the next full sync. For the mechanics, see [How Provisioning Works](/docs/concepts/provisioning).

## User data and metadata

When you create a server from an image, the wizard takes cloud-init user data (a `#cloud-config` or a script) and any instance metadata the
operator offers. Inside the server, read the metadata with `cloud-init query ds.meta_data.meta`.

## Set password

Sets a user's password in the running server through its guest agent. Without a username it is the image's
default user (`debian`, `ubuntu`, ...).

## Rebuild

Check the server name in the dialog before confirming. Opening another server closes the dialog without submitting it.
Rebuild replaces the boot disk with a fresh copy of an image, losing everything on it. The server keeps its addresses,
firewall and data volumes. Delete its snapshots first. The dialog offers the same images as **Create server**: the
public ones and, under **Your images**, the project's own. If the image is on another host and the image or the
server's boot disk uses local storage, the dialog refuses the rebuild without changing the server. Create a new
server from the image instead.

A rebuild starts the server, also one that was stopped. If the new disk does not start, the old disk is put back. If the
server then does not start either, for example because its host has no memory left, it stays stopped with a message on
its page: start it again later, or ask your operator.

The server keeps its firmware. An image that starts with UEFI is refused on a server that starts with BIOS: create a new
server from it. On a server that starts with UEFI, choose an image that can start with UEFI: the rebuild cannot check that.

## When a host fails

If the host of a server goes down, the server shows **Unknown**. It keeps its addresses and volumes, you are not charged for
the server itself while it lasts, and actions on it are refused until the host is back. It then shows as stopped: start it
again. Other servers in the project are not affected. To have a server restart on another host by itself, enable
**Protection**.

## Protection

The **Protection** tab turns on automatic restart on another host when the server's host fails. On local disks this
keeps a copy of the disks on a second host, with the data as of the last sync (anything written after it is lost),
and the copy is billed per replicated GiB once the first sync is done. On shared storage every host already reaches the
disks, so nothing is copied.

## Backups

When the operator has configured a backup store, the **Backups** tab lists the server's backups. If **Create backup**
is disabled, ask your operator to check backup storage. You can still restore or delete backups listed on the tab
(on a machine of a Kubernetes cluster, only delete them).
Restoring a backup replaces the server's disks. **Create backup** asks before it starts: a backup can take minutes, the server
keeps running, and it takes no other action until the backup is done. Backups survive a disk or node failure, but they
are deleted with the server: to keep a server's state beyond that, create an image.

## Snapshots

The **Snapshots** tab saves the state of the server's disks and rolls back to it, losing what was written
since. It protects against mistakes, not against disk or node failure. Local ZFS rolls back to the newest
snapshot only: delete newer ones first. A server with a disk on capacity storage cannot be snapshotted.
Right after a rollback the server is busy for some seconds. Deleting a snapshot then waits for it, up to about half a
minute, before it answers that the server is busy.

A snapshot marked **incomplete** is still being made or deleted, or was cut off by a fault of the host. You are not billed for
it and cannot roll back to it. If it stays like this, delete it and make a new one. If an action says that a backup or a
snapshot was cut off and left the server locked, contact support: trying again does not help.

**Tiếng Việt:** Bản chụp có nhãn **incomplete** đang được tạo hoặc xóa, hoặc đã bị ngắt giữa chừng do máy chủ vật lý gặp lỗi. Bạn không bị tính phí và không thể khôi phục về bản chụp này. Nếu nhãn không mất đi, hãy xóa nó và tạo bản chụp mới. Nếu một thao tác báo rằng việc sao lưu hoặc chụp đã bị ngắt và máy chủ vẫn bị khóa, hãy liên hệ bộ phận hỗ trợ: thử lại sẽ không có tác dụng.

A rollback keeps the network cards and addresses that the server has now, also when they changed since the snapshot. If they cannot be set back, the server stays stopped and the answer says what to do. If an earlier rollback left an old address on the public card, detaching the public network also releases the address reserved for this server.

**Tiếng Việt:** Khi khôi phục bản chụp, máy chủ giữ nguyên các card mạng và địa chỉ hiện tại, kể cả khi chúng đã thay đổi sau lúc chụp. Nếu không thể đặt lại mạng, máy chủ sẽ ở trạng thái tắt và thông báo cho biết cần làm gì. Nếu lần khôi phục trước để lại địa chỉ cũ, việc ngắt mạng công cộng cũng trả lại địa chỉ đang giữ cho máy chủ này.

On a protected server whose disks are copied to a second host, a snapshot may not be deletable until the next copy is
done. The **Protection** tab shows its state.

**Images** on the same page are something else: a full copy of the server's disk, to create new servers from.

## Public IP

For a server created from an image, attach a public IP from the server's **Network** tab, then reboot.
The guest brings the address up at boot, and it becomes the default route. Detach gives the address back.
For a server created from disk files, use a load balancer instead.

### Reverse name

A reverse name is the host name that DNS returns for a public IPv4 address (its PTR record). Receiving mail servers may check it against the name your mail server uses to greet them; a match does not guarantee delivery.

1. In your [DNS zone](/docs/guides/dns#records), add an **A** record for `mail.example.org` pointing to your public address, for example `192.0.2.7`.
2. If your operator offers reverse names for this address, set `mail.example.org` under **Reverse name** in the server's **Public IP** panel or on the load balancer page.
3. Configure your mail server to greet other servers with `mail.example.org`.

| What the page shows | Who acts next |
| --- | --- |
| No reverse name | Set a name if you need one. |
| Checking the DNS | The portal checks the DNS. |
| Add this record first | Add or correct the A record shown. The portal continues automatically when it points to this address. |
| Asked your operator | Your operator must ask the address provider to make the change. The portal checks for it automatically; provider timing varies. |
| Set | The portal wrote the record and is waiting to see it in public DNS. |
| Active | Public DNS confirmed the name. If the page warns that the forward record no longer matches, fix the A record. |
| Being removed | The portal checks for removal. If the address provider serves the record, your operator must ask them to remove it. |
| Failed | The portal retries DNS failures. Contact your operator if the message persists or reports a conflict. |

A name set by the provider before may be shown as kept. If the address still answers with a **previous holder's** name, wait for your operator's provider to remove it before relying on reverse DNS for mail. Your reverse name belongs to the address, not the server or load balancer: detaching or releasing the address starts removal.

## Servers with an NVIDIA driver inside

If your operator offers them, the images `ubuntu-2604-nvidia` and `ubuntu-2404-nvidia` have the NVIDIA driver, Docker and the NVIDIA Container Toolkit installed. Create the server with one of them and a flavor with a GPU, log in and run:

```bash
nvidia-smi
sudo docker run --rm --gpus all ubuntu nvidia-smi
```

The driver is NVIDIA's software, under [NVIDIA's licence](https://www.nvidia.com/en-us/drivers/nvidia-license/). The text is also on the server, in `/usr/share/doc/nvidia-kernel-common-620-server/copyright`.

**Kernel and driver are updated with a command of their own.** They have to match, so `apt upgrade` and the nightly updates leave both alone and update everything else. To move both to the newest pair, run this and reboot:

```bash
sudo proxcloud-gpu upgrade
```

If Ubuntu has not published the new kernel and its driver together yet, the command changes nothing and says so; run it again some hours later. Do it now and then: it is also how the server gets security fixes for its kernel.

**When it is refused.** A create or rebuild with these images answers `409` for a card that the driver does not support (older than Turing, a Tesla P40 or V100 for example), and for a GeForce card if your operator has not turned that on. A plain image goes with every card. On a plain `ubuntu-2604` or `ubuntu-2404` server you can install the same driver yourself in a few minutes: [the two scripts](https://github.com/mutex-solutions/proxcloud/blob/main/images/README.md#on-a-server-of-your-own) are the ones that make the image.

## Servers with several GPUs

A server gets the free GPUs that sit closest together, in the order of their places in the host. If the free ones are on two CPU sockets, the server is created on both, and its page shows which GPUs share a socket, for example "On 2 CPU sockets: GPUs 0-2 | GPU 3". To refuse that, check **Only create the server if all its GPUs share one CPU socket** in the create wizard (`gpuSameSocket: true` in the API, which then answers `409`).

- Set `CUDA_DEVICE_ORDER=PCI_BUS_ID` in the server, so that CUDA numbers the GPUs as the server's page does.
- **Resize** keeps the GPUs. It only goes to a flavor with the same GPU model and count.
- A stopped server keeps its GPUs and is billed for them. Delete it to give them back.
- A rollback or a restore is refused while another server uses a GPU that this one had then, and when your operator has reserved that GPU for Kubernetes nodes since. A server whose restore failed keeps its GPUs for the next one, until you delete it.

## Spread groups

Give servers the same spread group in the create wizard to place them on different nodes where possible.
With the strict option, creating one fails rather than share a node. Placement happens once, at create.
