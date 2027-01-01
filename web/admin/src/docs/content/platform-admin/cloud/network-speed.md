# Network speed

You can limit how fast the network cards of a customer's server are. The limit belongs to the flavor, and one server can have its own. Nothing is limited until you set it, and it adds nothing to a bill.

The number is for **each network card and each direction**: a server with 100 Mbps can receive 100 Mbps and send 100 Mbps at the same time, on its private card and on its public one. 1 Gbps is 1000 Mbps. It is an upper bound, and a single connection can stay a little below it.

## Set it on a flavor

Open **System → Flavors (Proxmox)**, edit a flavor and enter **Network speed**, from 1 Mbps to 100 Gbps. You need `admin:service:manage`. Customers see the speed when they choose the flavor for a server, a load balancer or a Kubernetes node group, and on the page of a server once it is in force.

| Network speed of the flavor | What happens |
|---|---|
| Never set | ProxCloud leaves the cards alone. A rate that you set by hand in Proxmox stays. |
| A number | Every server of the flavor is held to it. |
| Cleared after it was set | No limit. ProxCloud takes the rate off the servers' cards, also one that was set by hand. |

The table shows **No limit** for a flavor that was never set and for one that was cleared.

## When servers follow

New servers have the speed from the start, and a resize brings the speed of the new flavor. Servers that run already follow a change with the next sync, normally within about 15 minutes. No server restarts and no card is unplugged. Until then the flavor's row says how many are left, for example *3 of 40 servers still to follow*.

Some servers take longer:

- All servers of a project wait while one of its VMs is locked, for example by a backup, while a host of its VMs is down, or while a VM has a configuration change that waits for its next stop.
- A server waits while another action or a rebuild runs on it, and a Kubernetes node waits until it runs.
- The servers of a suspended project follow after the project is active again.
- A card without a bridge or without a fixed MAC address is left alone, because changing it would unplug it or give it a new address. The server stays *to follow* until you correct the card in Proxmox. The API's log names it.

To have it at once, open the project under **Client area → Projects** and press **Sync**.

If you delete a flavor that has a speed, its servers keep that speed. A form of it that was still open can no longer be saved. If you add a flavor with the same slug again, enter the speed too: left empty, it means no limit.

## Give one server its own speed

Open the server under **Client area → Cloud resources**. The card **Network speed** shows what is in force now, where it comes from, and who set it. With `admin:cloud_resource:manage`, **Change** offers:

- **As the flavor**: the server follows its flavor.
- **Own speed**: a number for this server alone. It stays through a resize, a restore and a migration.
- **No limit**: this server has no limit, whatever its flavor says.

If Proxmox cannot take the change now, for example during a backup, the card says *Not on the server yet* and the next sync sets it. Going back to **As the flavor** works differently: it is not left for the next sync. When Proxmox cannot take it now, you get an error and the server's own setting stays saved, so try again later. If that setting was itself still waiting, the next sync sets it.

An own speed replaces a rate that you set by hand in Proxmox, for good. If the flavor was never given a speed, going back to it takes the rate off and does not bring the old one back.

The VMs of Kubernetes node groups and of load balancers have no speed of their own, because ProxCloud replaces these machines with new ones. Set the speed on their flavor. Give a flavor meant for load balancers enough for the traffic of all the servers behind it.

## What is not limited

Managed databases, GitHub runners, sandboxes and functions, and physical servers have no limit from here.

The traffic of a server that sends faster than its limit is counted higher than what leaves the host: ProxCloud counts what the server sends before Proxmox drops the excess. What is dropped on the way to the server is not counted.

## Going back to an older version

Versions before v0.20.0 do not know the speed. Servers keep the rate they have, but nothing follows a change or puts a rate right. Saving a flavor there loses its speed, and a deleted flavor that had one shows up again as hidden.
