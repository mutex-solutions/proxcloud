# Networking

The **Network** group in the sidebar holds what connects your servers to each other and to the outside world: your private networks and the security groups that firewall them. Public addresses are attached to individual servers, as described below.

## Private networks

Start under **Network → Networks**, where you create the private networks your servers attach to. A project with no network yet needs one before its first server can be launched, and a server can only be launched onto a network your project owns.

Each network is a virtual network on the Proxmox VE cluster with an IPv4 subnet (more can be added, see below). Leave the range empty and ProxCloud picks a free one from the range your operator reserved for tenant networks, or ask for a specific CIDR inside that range. Address delivery depends on the zone your operator set up: where the zone runs a DHCP server (some simple zones), servers get their address over DHCP; everywhere else (VLAN and EVPN zones, simple zones without DHCP) ProxCloud assigns each server a fixed address and passes it through cloud-init, and the network's details show DHCP as off. You do not need to add a competing DHCP server. Outbound NAT (SNAT) is a separate subnet setting and depends on the operator's routing and egress configuration.

Creating a network can take up to about 20 seconds: the request returns only after the new network has been applied on every node of the site, and the dialog says so while it waits. The network is usable as soon as it is listed.

![The Create network dialog](/docs-img/create-network.png)

Your networks at the same location can talk to each other, except a network with its [own gateway](#own-gateway). The site firewall drops traffic to another project's private ranges by default. Where your operator offers it, you can [connect two networks](#connect-two-networks) to make an exception for those networks only.

A network can only be deleted once no server has an interface on it.

## Own gateway

A network can have a server of yours as its router and firewall, for example with OPNsense or pfSense. The other servers of the network reach the internet through it, as long as they have no public IP of their own. Choose this when you want to set the firewall rules, the NAT or the VPN of a network yourself. For a few open ports, [security groups](#firewalling-with-security-groups) and a public IP are less work.

The choice **Gateway** in **Create network** shows only on locations where your operator offers it. You choose it when you create the network: an existing network cannot be changed to it or back.

You install, update and secure the firewall software yourself. The portal does not support it and cannot tell whether it forwards traffic.

### What such a network does not have

- Load balancers, Kubernetes clusters, GitHub runners, physical servers and servers imported from disk files cannot use it.
- It has one subnet, one gateway server, and no outbound internet switch (SNAT) of the platform.
- It is not connected to the other networks of your project, and you cannot [connect it](#connect-two-networks) to any other network.
- File shares and other services on private addresses of the platform cannot be reached from it.

### Set up the gateway

You need the ISO of the firewall in **Compute → ISO media**, and a public network that your project may use. This public network must have a working IPv4 gateway. The portal does not show this before you attach it: ask your operator which one to use, or check in step 3.

1. **Create the network.** Under **Network → Networks → Create network**, choose **My own server (OPNsense, pfSense)**.
2. **Create the gateway server.** Open the network and press **Create gateway server**. Choose the ISO, a size and a disk, and leave **This server is the network's gateway** ticked. The server gets the first address of the network. This role cannot be given to a server later.
3. **Attach a public IP** on the server's **Network** tab, before you install. Then look at **Set these in the guest**: the public adapter must show a gateway. If it says **None configured**, stop here. Your firewall would have no way to the internet. Detach the public IP and choose another public network, or ask your operator for one with a gateway. If a gateway is shown, choose **More actions → Hard reboot**, so that the installer starts with both network cards. Nothing is installed yet, so nothing is lost. If the installer still shows one card, stop and start the server.
4. **Install** the firewall on the disk in the **Graphical (VNC)** console. OPNsense and pfSense differ here, see below.
5. **Stop** the server, press **Eject ISO**, then **Start** it. Until you eject the ISO, the server starts the installer again.
6. **Set the two cards** as described in the next section.
7. **Test the way out:** choose **Ping host** in the console menu of the firewall and enter an address on the internet.
8. **Create the other servers** in the network, not earlier: a new server needs the internet for its first updates. Do not attach a public IP to them: a server with its own public IP sends its internet traffic out there, past the gateway and its firewall.
9. **Check the firewall** in its web interface: outbound NAT, DNS and DHCP, see below.

### The two network cards

The server's page shows the values under **Set these in the guest**. Match each card by its **MAC address**. The names in the firewall, such as `vtnet0`, do not tell you which card is which.

| In the firewall | In the portal | Address | Gateway |
|---|---|---|---|
| LAN | Private adapter `net0` | Static: the address and prefix shown | None |
| WAN | Public adapter `net1` | Static: the address and prefix shown | The gateway shown |

If the portal shows an **MTU** for a card, set the same value in the firewall. With a larger one, small packets pass and large ones are lost.

**OPNsense.** The ISO starts a system that runs without installation. Log in to it as `installer` with the password `opnsense` to install it on the disk. After step 5, log in on the console as `root`. Choose **Assign interfaces** to set LAN and WAN, then **Set interface IP address** for each card. For LAN, give no upstream gateway and do not enable the DHCP server. For WAN, answer no to DHCP and enter the gateway.

**pfSense.** The current installer downloads the system while it runs. It asks for the WAN card and its settings first, so the public IP must be attached by then. After step 5, the console menu has **Assign Interfaces** and **Set interface(s) IP address**, with the same answers as above. With VirtIO devices, also tick **Disable hardware checksum offloading** under **System → Advanced → Networking** and restart pfSense. Without it, the other servers can have no or very slow connections.

The menus can change with the version. The documentation of the publisher is right where it differs from this page.

### Check the firewall

Open the web interface at `https://` and the LAN address, from a server on the same network. A server from an image with a desktop can do this in its **Graphical (VNC)** console. Change the default password first.

- **Outbound NAT must be on for WAN.** Both products do this by themselves when WAN has its gateway set: leave the mode on automatic. Without NAT nothing leaves, because the public card can send only from its own public address.
- **The DNS resolver must answer on LAN.** The other servers use the LAN address of the gateway as their default route and as their DNS server. Both products have a resolver that is on by default.
- **No DHCP server is needed.** The portal gives every server of the network its fixed address. Switch off a DHCP server on LAN.
- **Outbound rules are yours.** The gateway has no **Filter outbound traffic** switch: set such rules in the firewall.

### Open a port to a server

A connection from the internet to a server behind the gateway passes three places. All three must allow it:

1. The **security group of the gateway**: an inbound rule for the port. Security groups count only for the public card of the gateway. They do not filter what comes from your network.
2. The **firewall software**: a port forward from WAN to the private address of the server, with its firewall rule.
3. The **security group of the server**: an inbound rule for the port. A port forward keeps the address of the sender, so the source of this rule is the real address on the internet and not the gateway. The group `default` lets in only your project's own networks.

The gateway can send into its network from any address. On this network, a [rule by group](#rules-by-group) therefore also trusts your gateway.

### When it does not work

| What you see | What to check |
|---|---|
| A server does not use the gateway | It has a public IP of its own. Detach it and reboot the server. |
| Servers have no internet | The gateway runs and has its public IP. WAN has the address and gateway that the portal shows. If the portal shows no gateway for WAN, ask your operator. Outbound NAT is on. |
| An address on the internet answers, names do not | The DNS resolver of the firewall is on and answers on LAN. |
| Nothing passes at all | LAN and WAN are swapped: compare the MAC addresses. |
| Small requests work, downloads stop | The MTU of both cards, and on pfSense the setting for checksum offloading. |
| A server was created before the gateway worked | It could not finish its first updates. Run them yourself, or delete the server and create it again. |
| Trouble after a restore or a rollback of the gateway | The firewall has its old settings again: compare them with **Set these in the guest**. If the gateway is stopped, start it in the portal. |

### What it costs

The gateway server, its disk and the public IP with its traffic cost what they always cost. An ISO that you uploaded or imported is charged as storage. An ISO from your provider's catalog is free. Forwarding and private traffic cost nothing.

### Delete it

Delete the other servers first, then the gateway server, then the network. If you delete only the gateway, the other servers stay without internet until you create a new one. The new gateway gets the same private address. An ISO that you uploaded or imported stays in **ISO media**, and is charged, until you delete it there and the deletion is complete. An ISO from the catalog needs no cleanup.

## Reaching the internet

**Outbound** traffic uses the subnet's internet/SNAT setting where the operator offers it. A static address alone does not prove working gateway, DNS or firewall egress; contact the operator if the subnet has no working outbound route. Where the operator's own router serves the networks (VLANs), a network has no SNAT and no DHCP setting: it shows both as off, and outbound access is the router's.

**Inbound** traffic needs a **public IP**: a server gets a second network interface on one of the public networks your operator has set up, with one public address from that network's pool. The address is pinned to the server by its firewall, so the server can't use any other address on that network. Your operator decides which public networks your project may use.

Attach one on the server's **Network** tab (**Public IP** card → pick a public network → **Attach public IP**); **Detach** removes the NIC and returns the address to the pool. Through the API this is the server action `ATTACH_PUBLIC_NETWORK` (`POST /api/v1/project/{id}/cloud/{serverId}/action`, data `networkId` = one of the networks listed by `GET /api/v1/project/{id}/public-networks`) and `DETACH_PUBLIC_NETWORK`. Deleting the server returns it too. The guest configures the change at its next boot, so **reboot the server** after attaching or detaching. A server that is still booting may not let go of the interface: the detach is then refused and the server keeps its address, so try again when it has booted, or stop it first. While a server has a public NIC, its default route and outbound traffic go through the public address.

To spread inbound traffic across several servers behind one address, use a [load balancer](/docs/guides/load-balancers).

## Firewalling with security groups

**Network → Security groups** are the firewalls around your servers. Each group is a list of rules that allow traffic: **inbound** rules say what may reach the group's servers, **outbound** rules what they may reach. Attach one or more groups to a server; inbound traffic that no rule allows is dropped, and replies to connections the server opened need no rule. Every project starts with a default group. A common first rule is allowing SSH (port 22) from your own address.

A group has a name and an optional one-line **description**, given when it is created and shown in the list; it cannot be changed later.

A group named `k8s-<cluster id>` belongs to a Kubernetes cluster and firewalls its nodes ([Kubernetes](/docs/guides/kubernetes), "Firewall around the nodes"). You may change its rules; you cannot delete it or attach it to a server, and you cannot attach your own groups to a cluster's nodes.

**Deleting a group.** A group that a server still uses cannot be deleted: detach it first. While a server or an image of the project is being copied, wait until the copy is done. If a copy was interrupted, for example because a host failed, an unfinished VM can still use the project's groups. The message then gives its number: send that number to your operator, who has to remove the VM, and delete the group after that. Until then your servers and their rules work as before. Deleting the whole project waits for the same step.

**Tiếng Việt:** Không thể xóa nhóm bảo mật khi vẫn còn máy chủ sử dụng: hãy gỡ nhóm khỏi máy chủ trước. Khi một máy chủ hoặc ảnh của dự án đang được sao chép, hãy đợi sao chép xong. Nếu quá trình sao chép bị gián đoạn, chẳng hạn do máy chủ vật lý gặp sự cố, một máy ảo chưa hoàn chỉnh có thể vẫn dùng các nhóm bảo mật của dự án. Khi đó, thông báo sẽ cho biết số của máy ảo này: hãy gửi số đó cho đơn vị vận hành để họ gỡ máy ảo, rồi xóa nhóm. Trong lúc chờ, các máy chủ và quy tắc của bạn vẫn hoạt động bình thường. Việc xóa toàn bộ dự án cũng phải chờ bước này.

**Limits.** A project holds up to 10 security groups and 100 rules in them, unless your operator set other numbers for it. The `default` group and a cluster's group are the platform's and are not counted. A create or a rule beyond the limit is refused, and the dialog says so (`Quota exceeded for securityGroupRules: 100 in use, 1 requested, limit 100`); nothing is changed. Every project's rules end up in one firewall file of the site, which is why the number is bounded.

The rule form asks for:

- the **direction**: inbound or outbound;
- a **protocol** from a list: TCP, UDP, SCTP, ICMP, GRE, ESP, AH, IP in IP, OSPF, UDP-Lite, or any;
- a **port** or port range, for TCP, UDP and SCTP: the destination port;
- for ICMP, an **ICMP type**: every type, or one of echo request (ping), echo reply, destination unreachable, fragmentation needed, time exceeded and timestamp request. "Echo request" alone lets ping in and nothing else of ICMP;
- the **source** of an inbound rule, or the **destination** of an outbound one: an IPv4 range such as `203.0.113.0/24` or one address (empty for anywhere), or **the servers of a security group** (below);
- an optional one-line **description**, shown in the rule list.

The pencil on a rule opens the same form on that rule. Saving an edit is one action: the changed rule is added and then the old one is removed, so the traffic the rule allows is not interrupted. The edit sends the whole rule again, its ICMP type and its group included. If someone else changes the group in between, you are told that both rules are there; delete the old one.

The list shows each rule as the firewall holds it. A rule your operator made in Proxmox can be something this form does not make: a **Drop** or **Reject** in the Action column, a rule **switched off** (it filters nothing), a macro, a source port, a list of ports, a protocol given as a number, or a limit to one address on the server's side. Such a rule can be deleted here, not edited: the edit would lose those settings, so the pencil is greyed out. Delete it and add a new rule instead.

### Rules by group

A rule's source or destination can be **the servers of a security group** of your project, the same group included: "the servers of `web` may reach port 5432 of the servers of `db`". The rule follows the group: a server that joins it, leaves it or is replaced needs no change to the rule. Pick **The servers of a security group** under Source (or Destination) and choose the group.

This works only on **networks whose addresses the platform assigns** (networks without DHCP: VLAN and EVPN zones, and simple zones without DHCP). There each server is known by the one address the platform gave it, and its own firewall keeps it from sending from any other. On a network with DHCP, which is what a site makes by default, a neighbour on the network can send from a member's address, so nothing there can be let in by membership. The form names the networks of your project that qualify. A rule by group is refused while a server of the named group sits on a network with DHCP, and the message names the server; attaching such a server to a group that a rule names is refused the same way. A server's public address is never a member: a rule by group matches its private address. A group cannot be deleted while a rule of another group names it.

### Outbound traffic of a server

By default a server may open any outbound connection, and the outbound rules of its groups restrict nothing on it. A server's **Security** tab has the switch **Filter outbound traffic**:

- **Off** (open, the default): the server can send to any address.
- **On** (filtered): the server reaches only what the outbound rules of its security groups name, plus DNS to the resolver it was given. Port 53 to any other address stays closed.

**DNS answers every name.** A filtered server can still look any name up, and data can leave inside DNS lookups: the filter is not proof against that. Networks are IPv4 only, and no IPv6 leaves a server.

The platform checks every filtered server on each sync (every 15 minutes). A server found open (changed by hand in Proxmox) is filtered again in the same pass, and its Security tab says so until the next check confirms it. A snapshot rollback and a restore from a backup keep the setting the server has, on or off, whatever it was when the backup was taken. The answer to a saved outbound rule says on how many of the group's servers it is enforced ("Enforced on 1 of 3 servers that use this group").

The switch cannot be turned on for a Kubernetes cluster's worker or a load balancer's server, and not while the site's firewall is not enforcing (below). Turning it off is never refused. Through the API: the server action `SET_EGRESS_POLICY` with `egressPolicy` `allow` or `deny`, or `egressPolicy` at the server's create.

### When the site's firewall is not enforcing

Security groups and the outbound filter are enforced by the Proxmox VE cluster firewall, which is switched on for a server before its first boot. If your operator's site stops enforcing it (the firewall switched off, or a node that applies no change), the security group pages and the server pages show a banner: **This site's firewall is not enforcing**. While it shows, no rule and no filter is applied, so traffic they should stop reaches your servers. Groups and servers can still be changed and the rules apply again once the firewall is back; ask your operator.

![A security group with an SSH rule](/docs-img/security-group-rules.png)

What a security group does not do: there are no deny rules, no rule order and no logging. The API refuses a rule that asks for one of these instead of storing a wider rule than you asked for. If someone else changes the group while you have its page open, deleting a rule from your page answers that the rules have changed and reloads the list; delete the rule again from the current list. Nothing is deleted by the refused attempt.

With no group ticked when you create a server, the group `default` applies. Unchanged, it allows inbound traffic from the location's tenant address pool. The site firewall normally limits that traffic to your project's own networks, but a [connection](#connect-two-networks) can let in another network at the same location.

## Subnets and routing

A network can hold several subnets (**Subnets** tab), and a server picks one at create. Networks and
subnets of a project at the same location route to each other without a router to set up. Other projects
cannot reach them unless you [connect two networks](#connect-two-networks). A network
with its [own gateway](#own-gateway) is the exception: it has one subnet, no route to the others and cannot be connected. Each
subnet has its own outbound internet switch. Switched off, it takes up to a minute until the subnet's servers have
no way out, and their open connections end. This needs a clean-up script on the site's Proxmox nodes, which ProxCloud
cannot see from here: if a server still reaches the internet after a minute, ask your operator
([leftover SNAT rules](https://github.com/mutex-solutions/proxcloud/blob/main/docs/cloud-integration.md#leftover-snat-rules)).
The **Servers** tab of a network lists the servers with an interface
on it; it cannot be read while a host of the project's servers is down.

## Connect two networks

A connection (also called *peering*) lets two private networks reach each other by IPv4 address, with the
original source address. It costs nothing. Open **Network → Networks**, choose the network, then open
**Connections**. This tab is available only where your operator has enabled it. To connect networks at
different locations, the operator must also have set up a tunnel between them. A network with its
[own gateway](#own-gateway) cannot be connected.

**What opens as soon as you connect:** At the **same location**, the unchanged `default` security group
admits traffic from the peer, and the unchanged Kubernetes worker group opens TCP and UDP node ports
30000–32767 to it. Narrow those groups *before* connecting if you don't want that access. At **another
location**, the default rules open nothing to the peer: add a rule for its range and the ports you need to
the server's security group, or to the worker group for Kubernetes. Review any custom rules that already
allow the peer's ranges. Use address ranges, not the other project's security groups.

### In your own project

1. Choose **Connect a network → A network in this project** and pick the other network.
   Networks in the same project at the same location already reach each other and don't need a connection.
2. Choose **Connect network**. No one else needs to accept. Wait for **Connected** before using the path.

### In two projects

1. **Receiver:** Open **Connections** on the network you want to connect. Share its **Project ID** and
   **Network ID** with the requester.
2. **Requester:** Choose **Connect a network → A network in another project**, enter the two IDs and choose
   **Send request**. A waiting request shows only the IDs you entered, not whether the destination exists.
3. **Receiver:** Open **Connections** on your network, choose **Accept**, review both network IDs and all
   address ranges, then choose **Accept** in the dialog. If you don't recognize the request or don't want
   that access, choose **Reject** instead. The requester can **Cancel request** while it waits.

A new request from a signed-in browser user who can manage both projects can connect without a second
acceptance. A token doesn't get that shortcut across projects. Requests expire after seven days. If the
requester's subnets change before acceptance, the requester must send a new request. If the receiver's
subnets change after review, review the new ranges before accepting.

| Status | Meaning |
|---|---|
| **Waiting for you** / **Waiting for the other side** | No new path is open; the receiver hasn't accepted. |
| **Connecting** | Accepted; the platform hasn't confirmed the rules on every side yet. |
| **Connected** | The platform confirmed the rules. For different locations it also checks for a recent tunnel handshake. |
| **No answer between the locations** | The tunnel is down or cannot be confirmed. The connection can recover when the tunnel returns. |
| **Cannot be confirmed** | The platform cannot confirm the network path or rules. Ask your operator to check the location. |
| **Ending** | The platform is removing access and then cleaning up the connection. |

### What works over a connection

| Resource | What to use |
|---|---|
| Server without a public NIC | Use its private address; the subnet gateway routes the traffic. |
| Server with a public NIC | The public NIC is its default route. In the guest, add a route for each peer range via the private subnet's gateway, for example `sudo ip route add 198.51.100.0/24 via 192.0.2.1`. Replace both values with yours. Configure the route persistently if it must survive reboot; the portal doesn't change the guest. |
| Security groups | Rules still apply. Use the peer's CIDRs and allow only the required ports. |
| [Kubernetes](/docs/guides/kubernetes#firewall-around-the-nodes) | Use the nodes' private addresses and allowed node ports, not pod addresses. |
| [Load balancer](/docs/guides/load-balancers#let-the-traffic-in) | Use its public address only. A server on the peer network cannot be a backend target. |
| [Managed database](/docs/guides/databases#allowed-cidrs) | At the same location, add the peer's range to **Allowed CIDRs**. From another location, use the public endpoint. |
| DNS | No DNS is shared across the connection. Use IP addresses or your own DNS. |
| Suspended project | The connection stays in place and the Kubernetes control plane keeps running. The project's servers, including dedicated Kubernetes worker VMs, are paused. Node ports on paused workers do not answer. A suspended project cannot request or accept a connection; either side can still end it. |

There is no transit: connecting A to B and B to C does not connect A to C. You can't add or remove
subnets or delete a connected network until the platform confirms that its rules are gone.
On either side, choose **End connection** and confirm. New connections stop once the rules are removed.
Connections already open may last longer; there is no guaranteed cutoff time.

### Using the API

This example uses two project tokens with cloud-resource management permission. Set `PORTAL_URL` to your
portal URL, and use the actual project IDs, network IDs and tokens. In this same-location example,
`project-a` sends the request;
`project-b` accepts it. Read the incoming request from
`GET /api/v1/project/project-b/network-peerings?networkId=network-b` to get `PEERING_ID` and review both sets
of CIDRs before sending the second command. If acceptance returns `409`, follow the response message: for a firewall
conflict, ask your provider to check the rules. If the location could not be read (`503`), retry after a moment.

```sh
curl --fail-with-body "$PORTAL_URL/api/v1/project/project-a/network-peerings" \
  -H "Authorization: Bearer $TOKEN_A" -H 'Content-Type: application/json' \
  -d '{"networkId":"network-a","peerProjectId":"project-b","peerNetworkId":"network-b"}'

curl --fail-with-body "$PORTAL_URL/api/v1/project/project-b/network-peerings/$PEERING_ID/accept" \
  -H "Authorization: Bearer $TOKEN_B" -H 'Content-Type: application/json' \
  -d '{"localNetworkId":"network-b","localCidrs":["192.0.2.64/26"],"peerNetworkId":"network-a","peerCidrs":["192.0.2.0/26"]}'
```
