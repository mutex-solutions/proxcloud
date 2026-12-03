### Added

- **Security groups: a rule for one ICMP type, three more protocols, and a description on a group.** Nothing to do
  at the upgrade and nothing changes for a rule or a group that exists.
  - *ICMP type.* `ADD_RULE` and `UPDATE_RULE` take `icmpType` and `icmpCode` with protocol `icmp`: `0` echo reply,
    `3` destination unreachable, `8` echo request, `11` time exceeded, `13` timestamp request, each for every code,
    and the pair `3`/`4` (fragmentation needed). "Allow ping and nothing else of ICMP" is `icmpType: 8`. Proxmox
    stores an ICMP type by name and takes no number (`8` and `8/0` are refused by its API), so the portal maps the
    numbers to names, and refuses (`400`) a type or pair it has no name for instead of writing the nearest name,
    which would allow more than was asked. The six are the names that were written on the lab (Proxmox VE 9.2) and
    read back as rendered rules; Proxmox's API takes about thirty more, and they are refused until a lab run shows
    what a node's firewall makes of each. `LIST_RULES` shows `icmp_type`, `icmp_code` and `icmp_type_name` on such
    a rule, and it can be edited.
  - *Protocols.* `ipencap` (IP in IP), `ospf` and `udplite` join `tcp`, `udp`, `sctp`, `icmp`, `gre`, `esp` and `ah`,
    and each of the ten is also taken by its number as text (`"47"`); the rule is stored under the name. Refused
    with a text of their own: `vrrp`/`112` (as before), `icmpv6`/`58` (networks are IPv4 only) and `ipip` (on
    Proxmox that name is protocol 94, not IP in IP). Any other name or number is a `400`: the rule would land in
    the firewall file every project shares, and only these ten were rendered on the lab.
  - *Description.* A group create takes `description` (one line, 255 characters). It is kept on the portal's row
    and never sent to Proxmox, whose one comment per group holds the project and the name; the sync that ends a
    rule action and the periodic sync both carry it over the fresh read. There is no action that changes it yet.

  For a client: `UPDATE_RULE` replaces the whole rule, so an edit of a rule with an ICMP type must send `icmpType`
  again, or the rule becomes one for every ICMP type. The client console does not know the field until the console
  change of this release; do not edit such a rule there before. A rule made in Proxmox with an ICMP type gets a new
  `id` at the first sync after the upgrade (the id now fingerprints the type), and one with a type of the six can
  now be edited here. Only the rule of a group is written with an ICMP type: the create body of the cluster rules
  (tenant isolation) and of a server's own rules is byte for byte what it was. The six ICMP names and the ten
  protocols are lab-verified as rules (API answer and rendered nftables rule; traffic for echo request, `gre`,
  `esp`, `ipencap`); the portal's own path to them is tested against a fake Proxmox and PostgreSQL and has not run on a
  site.
