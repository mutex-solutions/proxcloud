# Networking

The **Network** group in the sidebar holds what connects your servers to each other and to the outside world: your private networks and the security groups that firewall them. Public addresses are attached to individual servers, as described below.

## Private networks

Start under **Network → Networks**, where you create the private networks your servers attach to. A project with no network yet needs one before its first server can be launched, and a server can only be launched onto a network your project owns.

Each network is a virtual network on the Proxmox VE cluster with an IPv4 subnet (more can be added, see below). Leave the range empty and ProxCloud picks a free one from the range your operator reserved for tenant networks, or ask for a specific CIDR inside that range. Address delivery depends on the zone your operator set up: where the zone runs a DHCP server (some simple zones), servers get their address over DHCP; everywhere else (VLAN and EVPN zones, simple zones without DHCP) ProxCloud assigns each server a fixed address and passes it through cloud-init, and the network's details show DHCP as off. You do not need to add a competing DHCP server. Outbound NAT (SNAT) is a separate subnet setting and depends on the operator's routing and egress configuration.

Creating a network can take up to about 20 seconds: the request returns only after the new network has been applied on every node of the site, and the dialog says so while it waits. The network is usable as soon as it is listed.

![The Create network dialog](/docs-img/create-network.png)

Your networks can talk to each other. They are isolated from every other project's networks: traffic towards another tenant's range is dropped.

A network can only be deleted once no server has an interface on it.

## Reaching the internet

**Outbound** traffic uses the subnet's internet/SNAT setting where the operator offers it. A static address alone does not prove working gateway, DNS or firewall egress; contact the operator if the subnet has no working outbound route. Where the operator's own router serves the networks (VLANs), a network has no SNAT and no DHCP setting: it shows both as off, and outbound access is the router's.

**Inbound** traffic needs a **public IP**: a server gets a second network interface on one of the public networks your operator has set up, with one public address from that network's pool. The address is pinned to the server by its firewall, so the server can't use any other address on that network. Your operator decides which public networks your project may use.

Attach one on the server's **Network** tab (**Public IP** card → pick a public network → **Attach public IP**); **Detach** removes the NIC and returns the address to the pool. Through the API this is the server action `ATTACH_PUBLIC_NETWORK` (`POST /api/v1/project/{id}/cloud/{serverId}/action`, data `networkId` = one of the networks listed by `GET /api/v1/project/{id}/public-networks`) and `DETACH_PUBLIC_NETWORK`. Deleting the server returns it too. The guest configures the change at its next boot, so **reboot the server** after attaching or detaching. A server that is still booting may not let go of the interface: the detach is then refused and the server keeps its address, so try again when it has booted, or stop it first. While a server has a public NIC, its default route and outbound traffic go through the public address.

To spread inbound traffic across several servers behind one address, use a [load balancer](/docs/guides/load-balancers).

## Firewalling with security groups

**Network → Security groups** are the firewalls around your servers. Each group is a list of rules that allow traffic: **inbound** rules say what may reach the group's servers, **outbound** rules what they may reach. Attach one or more groups to a server; inbound traffic that no rule allows is dropped, and replies to connections the server opened need no rule. Every project starts with a default group. A common first rule is allowing SSH (port 22) from your own address.

A group has a name and an optional one-line **description**, given when it is created and shown in the list; it cannot be changed later.

A group named `k8s-<cluster id>` belongs to a Kubernetes cluster and firewalls its nodes ([Kubernetes](/docs/guides/kubernetes), "Firewall around the nodes"). You may change its rules; you cannot delete it or attach it to a server, and you cannot attach your own groups to a cluster's nodes.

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

With no group ticked when you create a server, the group `default` applies. Unless you changed it, `default` allows traffic only from your project's own networks: nothing from outside reaches the server until a group allows it.

## Subnets and routing

A network can hold several subnets (**Subnets** tab), and a server picks one at create. All networks and
subnets of a project route to each other without a router to set up; other projects cannot reach them. Each
subnet has its own outbound internet switch. Switched off, it takes up to a minute until the subnet's servers have
no way out, and their open connections end. This needs a clean-up script on the site's Proxmox nodes, which ProxCloud
cannot see from here: if a server still reaches the internet after a minute, ask your operator
([leftover SNAT rules](https://github.com/mutex-solutions/proxcloud/blob/main/docs/cloud-integration.md#leftover-snat-rules)).
The **Servers** tab of a network lists the servers with an interface
on it; it cannot be read while a host of the project's servers is down.
