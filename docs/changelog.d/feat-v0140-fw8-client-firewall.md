### Added

- **Client console: the firewall of v0.14.0.** What the API of this release takes, the console now shows and asks
  for, on the security group pages and a server's Security tab:
  - *The rule form* asks for the direction (inbound or outbound), the protocol from the API's list (IP in IP, OSPF
    and UDP-Lite added), for ICMP one ICMP type (every type, echo request, echo reply, destination unreachable,
    fragmentation needed, time exceeded, timestamp request), and as the source or destination either an IPv4 range
    or the servers of one of the project's security groups. With a group it names the project's networks whose
    addresses the platform assigns, the only ones on which a rule by group works, and says why a network with DHCP
    is refused. An edit sends the whole rule again, its ICMP type and code and its group included: `UPDATE_RULE`
    replaces the whole rule, and an edit that left them out would have stored a rule for every ICMP type from
    anywhere.
  - *The rule list* shows each rule as the firewall holds it: the direction, the action (a `DROP` or `REJECT` an
    operator made in Proxmox in red, a rule switched off said so), the ICMP type's name, a macro, a source port, a
    limit on the server's side, and a remote group by its name with a link. A rule the form cannot express can be
    deleted and not edited. The note under an outbound rule no longer says it restricts nothing: it says the rule
    applies on a server whose outbound traffic is filtered, and after a save shows the answer's "Enforced on N of
    M servers that use this group".
  - *Groups* take a one-line description at the create, shown in the list.
  - *Refusals* (the project's limit of groups or rules, a member of the named group on a network with DHCP, a
    value the API refuses) are said inside the dialog, which keeps what was typed; an edit refused because the
    rules changed still closes and reloads the list.
  - *A server's outbound traffic*: a **Filter outbound traffic** switch on the Security tab (`SET_EGRESS_POLICY`),
    with the sentence that DNS stays open and answers every name, so data can still leave inside DNS lookups; a
    server set to filtered whose last check did not find it so (`egressEnforced` false) is not called filtered: the
    tab says each check writes the filter again and to treat its outbound traffic as open until one finds it.
  - *A site whose firewall is not enforcing* (`firewallEnforced.ok` false on the project's service): a banner on
    the security group pages and the server pages, and the switch cannot be turned on there.
  - The networks guide's security group section is rewritten for all of it. Mock e2e with axe in light and dark
    (`web/client/e2e/security-group-firewall.spec.ts`); the Security tab's group picker got the accessible name
    it lacked.
