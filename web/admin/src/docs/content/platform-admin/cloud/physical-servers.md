# Physical servers

Use **System > Physical servers** to enrol servers, prepare them as stock and follow their leases. The menu has the page only when the API runs with `PROXCLOUD_METAL_A_ENABLED=true`. You need `admin:service:manage`, also to read it.

The preparation of servers for rent also needs a site file with an `engine` and a `rental` section. The [Metal guide](https://github.com/mutex-solutions/proxcloud/blob/main/docs/metal-a.md) describes the file, the switch and the node setup. Read it before you connect hardware.

## Set up a node

1. Open **Settings**. Compare the values with your site file. To change one, change the file and restart the API.
2. Under **Wire script**, enter the Proxmox node and its port to the switch, then choose **Show script**. Read it and paste it into a root shell on that node. The page does not run it.
3. Test the node with a disposable server. Then choose **Record a node test** and enter the reference of your report. A restart of the node or a changed setup ends the record. Test again when the table says so.

## Enrol and prepare a server

1. On **Servers**, choose **Enrol a server**. Enter what you checked at the hardware: serials, system ID, MAC, all disks, switch port and wire VLAN. You can correct them only before the server is prepared or while it is quarantined.
2. Choose **Engine login**. Select the class and the system disk, and enter the address and login of the management controller (BMC). The password is stored encrypted. No page and no API answer shows it.
3. Switch the server off.
4. Choose **Prepare**. **This erases every disk of the server.** The list shows the current step and what it waits for. The server is stock when its state is **Available**.

A server that differs from what you enrolled, or a step that fails, ends in **Quarantined** with the reason. Remove the cause and correct the engine login if it was wrong. Switch the server off, then choose **Release**. The server goes through every step again and every disk is erased again. While it says **Not isolated yet**, the release is refused.

- **Correct** changes the record after a repair, for example a replaced disk, or after a typing error. Choose **Release** afterwards. After a new network card, first delete the server's old record at the install engine, as the [Metal guide](https://github.com/mutex-solutions/proxcloud/blob/main/docs/metal-delivery.md#a-machine-that-was-repaired-or-cannot-be-repaired) describes.
- **Retire** writes off a server that never comes back. It cannot be undone. A return that waits for the server ends, and its project gets the address and its place back. The portal has no proof then that the disks were erased: erase or destroy them yourself.

**Engine login** also works for a rented server when the address or the password of its BMC has changed. Keep the class and the system disk. The install engine gets the new login at once, and the customer keeps the server. While the portal works on the server it is refused: try again when the step has ended.

**Correct** and **Retire** are refused while a customer has the server. Record the return of its lease first.

## Turn a new server into a Proxmox node

The tab **New nodes** is there when the site file has a `hosts` section. The portal installs Proxmox VE, your installer host joins the server to the cluster, and the portal tests it and opens it for customers. It takes one server at a time. The [guide](https://github.com/mutex-solutions/proxcloud/blob/main/docs/metal-hosts.md) has the setup, every reason for a stop, and the limits.

1. Switch the server off. It must be new: not a member of a cluster and not a rental server.
2. Choose **Add a server** and fill in the form. The portal checks the hardware and erases nothing. It waits while the server is on.
3. When the list says **Waiting for your approval**, open the server. Compare the disks with the hardware. The portal cannot see what is on them.
4. Choose the system disk, type the chassis serial, and choose **Erase the disk and install**. **Everything on that disk is lost.** You approve once; the rest goes by itself.
5. After the installation the server waits for the installer host. Its timer finds it within about a minute. Without the timer, run `make servers` there.

Customers' servers and volumes stay off the node until its state is **Open**.

- **Stopped** shows the reason. Remove the cause and choose **Try again**. Before the installation this checks the server again and asks for a new approval. After it, the join goes on. Neither erases anything.
- **Cancel this server** forgets it, so that you can add it again, for example after a typing error. It is refused while the portal or the installer host works on the server, and while the node is in the cluster: take it out with `make remove-node` first. The power of the server is not touched.
- **Show cancelled** adds the cancelled servers to the list.

After a restore of the portal's database, follow [these steps](https://github.com/mutex-solutions/proxcloud/blob/main/docs/metal-hosts.md#after-a-restored-database) **before you start the portal again**: its saved work could switch off a server that is in use. A node that joined after the backup is not known as closed. Do not remove a node only because this list does not have it: nodes that were not added here are never in it.

## Let a project rent

A project can rent only when it has a limit. On **Settings**, choose **Set a limit** and enter the project ID. `0` stops new rentals. A lower limit does not end a rental. The table also shows which projects may install from [their own ISO](https://github.com/mutex-solutions/proxcloud/blob/main/docs/metal-iso.md#allow-it-for-operators).

## Leases

**Leases** lists every assignment, also ended ones. Open one to see its state, the state of its port with the time of the last check, and its receipts.

- **Detach** closes the port of the server. The project loses the network connection and keeps the lease. The button is there while the port is wanted open.
- **Restore** gives a rental back to its project after a port fault, with its disks and its address. The button is there while the rental is **Quarantined**. Find out first who changed the port. Each fault needs its own reference. The charge starts again with the restore; the time in quarantine is not charged.
- **Return** records the authorized return. For a server that you assigned by hand, the address stays held until you record the isolation and the erase of the disks through the [Admin API](https://github.com/mutex-solutions/proxcloud/blob/main/docs/metal-delivery.md#stage-a-delivery). Such a server never comes back to stock.

**Network: Down** says that the port of a delivered rental is not confirmed open, for example while its Proxmox node restarts. The portal opens it again by itself, and the charge goes on. **Check failed** has the reason.

When a change is refused because the lease changed in the meantime, open the lease again and check its state before you repeat it.
