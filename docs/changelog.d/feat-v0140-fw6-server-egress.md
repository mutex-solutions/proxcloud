### Upgrade notes

- **Servers: every server stays open at the upgrade; a NIC change no longer reopens one.** No server, rule or
  option is written by the upgrade, no record is made, and a stored outbound rule of a security group still
  restricts nothing until someone sets a server that uses the group to `deny` (below). One thing a NIC attach or
  detach did before is gone: it wrote `policy_out ACCEPT` on the server's firewall each time, so a server set to
  `DROP` by hand in Proxmox was opened again by it. Now only a server's create and `SET_EGRESS_POLICY` write that
  option; a server set to `DROP` by hand stays so (the platform's sync does not read or repair it: only a server
  set to `deny` through the API has a record the sync checks).

### Added

- **Servers: an outbound filter per server (`egressPolicy`).** A server is `allow`, as every server was, or `deny`:
  then only what the outbound rules of its security groups name leaves it, plus DNS. Off until someone with the
  manage permission sets a server to `deny`; nothing changes for a server that is not.
  - *The switch.* The server action `SET_EGRESS_POLICY`, data `egressPolicy` (`allow` or `deny`), and the same key
    on a server create (absent = `allow`). `deny` writes, in this order: a record of what was asked (collection
    `server_egress_policies`: provider, server, the VM's uuid, who, when), the platform's own rules on the VM
    (comment `proxcloud:egress`), then `policy_out DROP` with the firewall on and every NIC filtered. A step that
    fails answers an error and leaves the record, so the next sync finishes the tighter state; a server is never
    set to `DROP` before its DNS rule is there. `allow` writes `policy_out ACCEPT` first (a failure changes
    nothing), then removes the record and the platform's rules. Each flip is an audit row (`SERVER_EGRESS_POLICY`,
    verb `deny` or `allow`). Refused (`409`): `deny` while the site's firewall is not enforcing
    (`firewallEnforced.ok` false), and either value on a worker node of a Kubernetes cluster or on a load
    balancer's server, both inside `pve.Service`. Opening a server is never refused for the site's state.
  - *DNS stays open, and only DNS.* The platform opens UDP and TCP 53 to the resolver the server was really given,
    and nothing else: on a network with DHCP the vnet's gateway (the node's dnsmasq hands it out), on a network
    without DHCP the VM's own cloud-init `nameserver`, else the node's DNS, which Proxmox's cloud-init drive gives a
    server that sets none. Port 53 to any other address stays closed. DNS answers every name, so a filtered server
    can still send data out through DNS lookups: this switch is not proof against that. The DHCP lease needs no
    rule. IPv4 only: no IPv6 leaves a server the product makes, under either policy (the address filter is IPv4
    only).
  - *What a server shows.* Server rows carry `egressPolicy` (`allow` or `deny`, what was asked) and, on a `deny`
    server, `egressEnforced` (false when the last read found the server not filtered). Both are put on the row
    when it is answered and never stored on it. The answer of an outbound rule of a security group now says on how
    many of the group's servers it is enforced ("Enforced on 1 of 3 servers that use this group. ...") in place of
    "restricts nothing": a server counts when it is `deny` and its last read found it filtered.
  - *The sync checks and repairs a filtered server.* Each pass reads every server that has a record: the firewall
    on, `policy_out DROP`, `firewall=1` on every NIC, and the platform's DNS rules against the server's resolver
    now. One that does not read so (a restore of a backup taken before the flip, a hand edit in Proxmox) gets
    `egressEnforced: false` and one audit row (`SERVER_EGRESS_NOT_ENFORCED`), and the same pass writes the rules,
    then `DROP`, back; the next pass reads it enforced again. A changed resolver rewrites the DNS rule, with an
    audit row (`SERVER_EGRESS_DNS_RULE_REWRITTEN`). A server without a record is never read or written; one that
    cannot be read is left as it is; a record whose vmid now holds another VM (another uuid, or another project's
    pool) is dropped. On the lab a filter survived a rebuild, a resize, an offline move and a snapshot rollback (a
    rollback does not touch the VM's firewall file); a restore from a backup was not run there.
  - *Creates.* A server is created with its policy written explicitly before its first boot: a clone carries its
    source's firewall file, so a server made from an image of a filtered server would otherwise start with `DROP`
    and none of the platform's rules. Only the create and `SET_EGRESS_POLICY` name `policy_out`; a NIC attach or
    detach, a group change, a rebuild, a resize and a power action leave it as it is.
  - Lab-measured as Proxmox objects (spike V4 to V6: `DROP` acts within 6.1 s both ways and cuts no open inbound
    connection, the DNS rules open exactly the named resolver on both zone kinds, a DHCP renewal passes under
    `DROP`); the portal's own path is tested against a fake Proxmox and PostgreSQL and has not run on a site. The
    client console does not offer the switch yet (the console change of this release); until then the security
    group page still says that outbound traffic is always allowed. `docs/api.md`, `docs/cloud-integration.md`.
