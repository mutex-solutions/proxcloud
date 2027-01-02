# New physical servers as Proxmox nodes

The portal installs Proxmox VE on a new server, the installer host joins it to the cluster, and the portal tests it with one virtual server and opens it. You fill in one form and approve once. It is off until the [site file](metal-a.md#site-file-wire-and-engine) has a `hosts` section, and it takes one server at a time.

**Status:** tested with simulated management controllers (BMC), engine and Proxmox only. Take a server that holds no data for the first run with each server model.

## What you need

| | |
| --- | --- |
| Cluster | A registered Proxmox provider with an Ubuntu or Debian [template](template-updates.md). Every member of **every** registered Proxmox provider must be online, including disabled providers. Each provider's token must be able to read the member list and each node's disks (`Sys.Audit`, included in the [standard roles](proxmox-permissions.md)). |
| Network | The destination provider needs **per-project EVPN** (`config.network.isolation: evpn-per-project`), a default EVPN zone and a tenant IPv4 pool. In the installer inventory, use `proxcloud.network.kind: evpn` and `proxcloud.network.isolation: evpn`. The default `shared` isolation cannot run the test, even with an EVPN zone. Enrolment checks these settings before it reserves the server and blocks network changes. |
| Install engine | The [Ironic package](ironic-packaging.md), chart `0.1.2` or later, with `networks.hosts` and `isoServer` set. An older chart ignores `networks.hosts` without an error ([where to get it](ironic-packaging.md)) |
| Installer host | The machine with the installer's inventory, root SSH to a member, and the Admin API key. It joins the nodes: the portal has no root access to them |
| Server | New and **switched off**. A BMC with Redfish and virtual media, UEFI boot, and one untagged network card in the management network of the cluster. One disk for the system: a single disk, or a volume of a hardware RAID controller. Every disk shows a serial of its own |
| Address | A free IPv4 address in the management network. The engine's agent uses it, too, so no DHCP is needed |

The new node needs the same storage layout as the members, because the cluster's storage list replaces its own ([installer](install.md#add-a-portal-installed-proxmox-server)).

## Switch it on

1. On the installer host, in `installer/`, run `make server-media INVENTORY=inventory/mysite`. It makes the install image and prints a volume, a mount, `iso` and `isoSHA256`.
2. Open the way between the engine and the new server in the values of the Ironic chart, and apply them. `isoServer` is where the engine gets the image, the origin of `hosts.baseURL`:

   ```yaml
   networks:
     hosts: 198.51.100.14/32   # address of the new server, or the management network
   isoServer:
     cidr: 192.0.2.10/32
     port: 3000
   ```

3. Add the `hosts` section to the [site file](metal-a.md#site-file-wire-and-engine). It needs `engine`. Without rental servers you can leave `wire` and `rental` out. `sshKeys` must have the public key of the installer host: nobody gets a root password.
4. Add the printed volume and mount to the [portal settings](install.md#more-portal-settings), with `PROXCLOUD_METAL_A_ENABLED` and `PROXCLOUD_METAL_SITE_FILE` if they are not there yet. Run `make upgrade`. After a change of the site file alone, restart the API. A wrong field stops the start and is named in the log.
5. Set up the [timer](install.md#add-a-portal-installed-proxmox-server) on the installer host. It runs `make servers` every minute. You can also run the command by hand.

**System > Physical servers** now has the tab **New nodes**. It needs the permission `admin:service:manage`. The same way is open [over the API](api.md#new-proxmox-servers).

## One server, from the box to open

1. **Connect and switch off.** Plug in power, the BMC and the management card. Leave the server off. Check by hand that no disk holds data.
2. **Add a server.** Enter the node name, the management address, the chassis serial, the MAC address of the management card, and the address, Redfish system ID and login of the BMC. The node name must not be another host or a group in the installer's inventory. The portal reserves `all`, `ungrouped`, `localhost`, `pve` and `mgmt`; check the site inventory for other names before approving installation. The system ID is the last part of the entry under `/redfish/v1/Systems`: often `1`, on Dell `System.Embedded.1`. The password is stored encrypted and never shown.
3. **Wait for the check.** The engine starts its inspection system on the server and reads serial, network cards and disks. Nothing is erased. The server must show the serial and the MAC address that you entered. A name, an address or a disk serial that a cluster member has is refused, and so is hardware of a rental server.
4. **Approve.** Open the server, choose the system disk by serial and size, and type the chassis serial. **Everything on that disk is lost.** The installer can also rename an old Proxmox volume group on another disk. This is the only approval: the rest goes by itself.
5. **Installation.** Leave power and virtual media under the engine's control. The portal inspects the server again and compares it with what you approved. It checks cluster membership and disk serials again before inserting the image and before booting it. It starts the installer once, waits for two readings at least a minute apart with the server off, verifies that the drive is empty after ejection, starts from disk and deletes the engine record, BMC login and root password hash.
6. **Join.** The next run of `make servers` finds the server. First the portal closes the name: from here on no customer's server and no volume goes to that node. Then the installer host checks the machine, brings it to the Proxmox version of the cluster, joins it and builds its templates.
7. **Test.** The portal starts one VM on the node in a temporary EVPN network. It must connect to `hosts.testTarget` and get no answer on port `8006` of the new node or another member. A refused connection counts as an answer. The portal removes the VM and network. If anything remains, the test fails and lists it. Neither the node nor the test VM is billed to a project.
8. **Open.** The installer checks for guests outside the portal's view. Only templates in `pc-templates` may remain. The portal verifies that the node is online at the expected address, the cluster has quorum, the nftables firewall is on and the default storage profile's store is active. Only then can customers' servers and volumes go there. The installer lifts HA maintenance and adds the node to `servers.yml` for later commands.

Not part of this: platform machines, node groups of Kubernetes clusters and runner pools have node lists of their own. Add the node there yourself if you want them on it.

## When it stops

The list and the server's page show the reason. Remove the cause, then choose **Try again**. Before the installation has ended this starts a new check, which needs a server that is off, and then a new approval. After it, the join goes on. Neither erases anything.

| Reason or wait | What to do |
| --- | --- |
| The machine is not off | Switch it off at the server or its BMC. The portal does not do it, because it could be another machine. The wait ends after 90 minutes |
| The engine cannot reach the BMC, or could not log in to it | Check address, login, certificate, system ID and the route from the engine. To correct one, cancel the server and add it again |
| The chassis serial does not match, or the data MAC is missing | The BMC belongs to another machine, or there is a typing error. Compare at the server, cancel, and add it again |
| A disk shows no serial, or a serial shows twice | The installer could not name the disk safely. Give the RAID volume a name of its own in the controller, or remove the disk |
| The name, address or a disk belongs to a Proxmox member | Check the identity and storage mapping. Never disconnect a member's live disk. If a shared volume is visible on the new server, remove its mapping from the new server only. If membership cannot be ruled out, the portal leaves power alone. |
| A member is not online | The portal must see all members of all providers. Bring the node back, or [take it out of the cluster](install.md#remove-a-node) |
| A provider could not be read | Restore access to the provider. At ISO insertion or boot, the portal keeps the approval and retries within that step's time limit (2 hours or 15 minutes, respectively) |
| The engine refused its record of the server | The engine package is older than chart `0.1.2` |
| The install image is missing, changed or has no unique answer marker | Run `make server-media` again, and put the printed path and digest into the site file together |
| The BMC does not insert the ISO | The engine must reach `hosts.baseURL` (`isoServer`), and the BMC must allow virtual media. The engine's log has the cause |
| The disks or their sizes changed since approval | Look at the disks. Try again and approve what the new check shows |
| The installer did not start, or found no disk with this serial | It ended in under three minutes. Look at the screen over the BMC. The disk may or may not be written |
| Step `host_install_run` took longer than 90 minutes, or it is not known whether the installer ran | Check the screen and power state at the BMC. The disk may already have been written. The portal will not boot the installer again without a new check and approval. |
| The test's SDN zone already exists | The portal will not reuse an unverified zone. Check its ownership and contents before removing anything. Retry after resolving the conflict. |
| `prepare failed: Wait for root SSH` | Check the installer journal. A reinstall or address reuse can leave an old SSH host key. Verify the new key at the server console. Then run `ssh-keygen -R ADDRESS` as the installer account on the installer host, and choose **Try again**. Do not remove the old key for an unexpected change until you know what is answering. |
| `prepare failed: Upgrade packages with pve-manager pinned to the member version` | Package output is hidden because it may contain source credentials. Run `apt-get update` and `apt-cache policy pve-manager` as root on the new node. Check that the sources work and offer the exact version from the member used for the join, then choose **Try again**. Do not share raw output that contains credentials. |
| A reason with `prepare failed`, `add-node failed`, `test failed` or `open failed` after the node name | Check `journalctl -u proxcloud-servers.service` on the installer host. A node that is only half in the cluster is not repaired by another installation: take it out with `make remove-node`, cancel, and start again. |
| From a customer network on the node, an address answered or did not answer | The sentence names each address. `8006` open: check the host firewall and EVPN of the node. The test target closed: check the node's way out and that the target accepts connections |
| Network changes are paused, or another network change is being applied | Follow the pause reason shown by the test. If another change is being applied, wait for it to finish and retry |
| The test did not end: the portal was restarted | Check **Left by the test**. A clone interrupted before tagging may remain in `pc-templates`. Before deleting it, verify on the new node that it is the interrupted test VM. A name match alone does not prove ownership. The retry cleans up leftovers it can identify; it does not remove an untagged VM from an earlier test or an unverified SDN zone. Remove a zone left without its network by hand only after confirming it belongs to the test. |
| The node stays closed, with a list | Each part names what is missing: quorum, the nftables host firewall, the default storage on this node, or a virtual machine that is on it already |
| On hold: a database was restored | See [below](#after-a-restored-database) |

<details>
<summary>Tiếng Việt: Thử lại khi cài đặt hoặc kiểm tra máy chủ</summary>

Nếu không đọc được dữ liệu của một nhà cung cấp ngay trước khi gắn ISO hoặc khởi động trình cài đặt, cổng quản trị
vẫn giữ phê duyệt và tự thử lại trong thời hạn của bước đó (lần lượt là 2 giờ và 15 phút). Nếu phép kiểm tra báo
thay đổi mạng đang bị tạm dừng, hãy xử lý theo lý do hiển thị. Nếu một thay đổi mạng khác đang được áp dụng, hãy
đợi thay đổi đó hoàn tất rồi thử lại.

Nếu cổng quản trị khởi động lại trong lúc kiểm tra, hãy xem những tài nguyên còn sót lại trước khi thử lại. Lần kiểm
tra tiếp theo chỉ dọn các VM thử nghiệm có thẻ và các mạng mà cổng quản trị xác định được. Chỉ xóa thủ công VM
không có thẻ hoặc vùng SDN còn lại mà không có mạng sau khi xác nhận chúng thuộc về phép kiểm tra.

</details>

While the server is `joining` you cannot cancel it: `make servers` may be adding it to the cluster right now. Let it finish. If nothing moves in **Installed**, **Joining** or **Tested**, check the timer and its journal. An inventory conflict before the join appears in the journal, not in the console.

**Cancel** forgets the server, so that it can be added again. It is refused while the node is a member of a cluster, also for one that is open. Follow [Remove a node](install.md#remove-a-node) first. The portal does not touch the power: if the server still runs, switch it off yourself.

## What the portal cannot see

- **The contents of a disk.** The inspection shows name, size and serial, no partitions, LVM or Ceph. A disk with data looks like an empty one.
- **Former members.** A server that was taken out of a cluster, or belongs to a cluster that is not registered here, is not recognised by its disks. Only disks of present members and enrolled servers are.
- **Guests outside its own pools** on the new node. `make servers` looks for these as root before it asks the portal to open.

## After a restored database

The restored records are older than the cluster, and that is a danger in two ways:

- A node that joined after the backup was made is **not known as closed**: the portal would place customers' servers on it, tested or not. Closing Metal does not prevent that.
- Work that was saved on its way goes on, also with the timer stopped. It can start an installation, or **switch off a server that is a member by now**. Metal does not always close by itself: when the databases of the portal and the engine went back to the same moment, it stays [open](metal-delivery.md#when-the-engine-or-the-portal-lost-its-database), and the work goes on as soon as the API starts.

So do this **before you start any replica of the API** on the restored database:

- Stop the timer on the installer host, and make sure that no `make servers` runs.
- Keep customers out, as after [every restore](portal-database-backup.md#after-a-restore-of-an-older-database).
- Switch the [maintenance jobs](jobs-scheduling.md#maintenance-jobs) off for every replica: `PROXCLOUD_JOBS_MAINTENANCE_ENABLED=false`, which is `jobs.maintenance_enabled: false` in the installer's configuration and `api.jobs.maintenanceEnabled: false` in the chart.

Then start the API. If it runs already with these jobs, restart it without them now. No saved work on physical servers runs after that. **New nodes** and the two addresses of step 2 can be read, but every change of a new server is refused.

1. **Members of the cluster.** Compare `pvecm nodes` with the members that you know from before the backup, and with the installer's inventory: the group `pve` in `hosts.yml`, and `servers.yml`, where `make servers` writes a node only after it was opened.
   - **New nodes** lists only servers that were added there. A member that came into the cluster in another way is never in it. **A missing entry alone is no reason to remove a node.**
   - For a member that you cannot place, look at the output of `make servers` (`journalctl -u proxcloud-servers.service`). `NODE: open and in servers.yml.` says that it was opened: leave it as it is.
   - Only a member that `make servers` joined after the backup and that was not opened is untested. The list does not have it, or shows it as not closed in a state before **Joining**. Take it out with [`make remove-node`](install.md#remove-a-node) before you let customers in.
2. **Work on its way.** `GET /admin-api/v1/metal/fence` has it in `work`, also when `closed` is `false`. Where `machine_id` is an `id` in `GET /admin-api/v1/metal/hosts`, it is the work of a new server. Find that server by its chassis serial, and check where it is now.
   - It is still the new server, at that step, and nobody else uses it: the work can go on.
   - It is a member by now, it is used for something else, or you are not sure: disconnect its BMC from the network of the engine **before step 3**. The job then ends in **Stopped**, after some hours at most. Connect the BMC again only after that.

   Work of other machines is that of [rentals](metal-delivery.md#when-the-engine-or-the-portal-lost-its-database): check it in the same way. Do not open Metal yet: without the maintenance jobs the engine is not asked.
3. **Switch the maintenance jobs on again**, also on every replica. If Metal is open, the work of step 2 goes on at once. Read `GET /admin-api/v1/metal/fence` again: now it compares the marks and the records of the engine, too. If `closed` is `true`, settle what it lists and [open Metal](metal-delivery.md#when-the-engine-or-the-portal-lost-its-database). If it is `false`, there is nothing to open.
4. **Settle each entry** that is not as the list shows it:

   | State | What to do |
   | --- | --- |
   | **Waiting for your approval**, **Installed**, **Tested**, **Stopped** | Cancel it. This is refused while the node is a member. |
   | **Checking**, **Installing**, **Testing** | The portal works on it, and cancel is refused. Wait until the state changes, then cancel. |
   | **Joining** | Cancel is refused. If it is the right server, start the timer, and the join goes on. If not, leave the timer off, make sure that no `make servers` runs, and send `POST /admin-api/v1/metal/hosts/{id}/stop` with a `reason`. Then cancel. |

   An entry of an opened node that the list shows in an earlier state cannot be cancelled while the node is a member. The node can stay in use, but no other server can be added until it is taken out of the cluster.
5. Start the timer again.

## Before you go back to an older version

An older version does not know that a node is closed, and it refuses a site file with `hosts`. Open or cancel the server that is on its way first, and stop the timer. Then change the site file:

- **The file has a valid `wire` section:** remove the `hosts` section.
- **The file has no `wire`:** do not only remove `hosts`. Every version refuses a file that has neither (`wire.bridge must be a bridge name`). Put back the site file that you had before. If you had none, take `PROXCLOUD_METAL_SITE_FILE` out of the portal settings.

These steps alone switch the feature off without changing the version. Nodes that are open stay as they are.

To go back to a release before 0.20, also stop all API replicas and restore the pre-upgrade portal database backup before starting the older version. Follow the [Helm or installer](../deploy/charts/proxcloud/README.md#going-back-from-0200) or [Compose](../deploy/compose/README.md#upgrade) procedure.

## Limits

- One server at a time per provider, with per-project EVPN. Finish or cancel work before changing `site` or `serviceId`. The list, actions and installer timer only see the configured site and provider. Changing them does not open a closed node.
- One untagged management card with a static IPv4 address: no bond, no VLAN, no second Corosync link.
- One system disk. ZFS mirrors are not made; a hardware RAID volume works.
- Data disks, new storages and Ceph OSDs are yours to set up, and so are mapped GPUs and high-availability rules.
- No search for BMCs, no PXE, no firmware updates or load tests, no change of the BMC password.
- The portal does not remove, replace or install a node again. Removing is [`make remove-node`](install.md#remove-a-node).
