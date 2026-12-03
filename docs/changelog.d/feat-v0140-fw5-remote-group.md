### Added

- **Security groups: a rule can allow the servers of a group** ("from the servers of group `app`"), in place of a
  list of addresses. Off until a tenant writes such a rule; nothing to do at the upgrade, and no rule, group or
  server that exists changes.
  - *The rule.* `ADD_RULE` and `UPDATE_RULE` take `remoteGroupId`, a security group of the same project, in place of
    `remoteIpPrefix`, for inbound and outbound rules. The rule stays right when a server joins or leaves the group
    or is replaced. `LIST_RULES` shows it with `remote_group_id`. A group of another project is a `404`.
  - *Only on networks whose addresses the platform assigns.* A member is let in by the one private address the
    platform gave its server (a network without DHCP: an EVPN or VLAN zone), which that server's own filter pins it
    to. On a network with DHCP, the kind a site makes by default, a neighbour can send from a member's address
    (lab: 40 of 40 tries), so the rule is refused (`409`, the message names the server) while the named group has a
    server there, and such a server is refused the group (`ADD_SECURITY_GROUP`, and a server create) while a rule
    names it. A site with only DHCP networks gets the refusal and nothing else. A server's public address is never
    a member. The group of a Kubernetes cluster can be named: its members are the cluster's reserved worker
    addresses.
  - *How it is kept in Proxmox.* One cluster IP set per named group, `<group id>-m`, and the rule's remote is
    `+dc/<set>`; the set is made with the first rule that names the group and deleted with the last. Only a set and
    its entries are new in the cluster's firewall file; the cluster's own rule list is not written. A new or removed
    member acts within one firewall cycle of a node (about 6 seconds on the lab). The provider sync puts every set
    right again and writes nothing from an incomplete read.
  - *Deleting a group.* Refused (`409`) while a rule of another group names it, with that rule in the message. And
    the check that no server still uses a group now runs inside the delete itself, under a lock per provider that
    attach, detach, the rule writes and the sync share: the lab showed that Proxmox deletes a group a server still
    references without a word, and that server's node then applies no firewall change at all until the reference
    is gone. Before, the check and the delete were two steps with nothing between them to stop an attach. When
    that lock stays busy for 30 seconds an action answers `409`, "try again".
  - *An address before it is reused.* A server's private address leaves every member set before it goes back to
    the pool, on every way an address is released (server delete, a failed create, the cleanup of servers deleted
    outside the portal, project deletion); when Proxmox does not take the removal, the address stays allocated.

  Not in this change: the console (it does not offer the field until the console change of this release, and an
  edit of such a rule there would store it without its group: do not edit one there before), and the group picker's
  sentence on which networks qualify. A project's rule limit counts a rule by group as one rule; a set's entries are
  not counted. Lab-verified as Proxmox objects (the rule shape, the set, add and remove within 10 seconds, an empty
  set matching nothing, both dangling cases); the portal's own path is tested against a fake Proxmox and PostgreSQL
  and has not run on a site.
