### Fixed

- **Security groups: four places where the firewall said or did something other than what was there.** No site
  setting, nothing to do at the upgrade, and nothing is written to Proxmox by it. A group that holds only rules
  made with `ADD_RULE`, and a project's `default` group as the platform made it, are listed exactly as before. One
  row changes at the first sync: the group of a Kubernetes cluster that has LoadBalancer addresses, whose rule
  "LoadBalancer Services (MetalLB addresses)" was listed as "anything from anywhere" and now carries
  `local_ip_prefix` with those addresses.
  - *A security group cannot be put on a load balancer's server by any caller.* The refusal was in the request
    handler alone; `pve.Service.AttachSecurityGroup` now makes it itself (`409`), as it does for a worker node. A
    balancer's server keeps its rules whole, and a group on it would be dropped by the next push.
  - *Taking a group off a server sends Proxmox the digest of the rule list.* The server's rule is deleted by its
    position. A group attached by someone else between the read and the delete lands at position 0 and shifts the
    rest, and the delete then removed that other group's reference. Proxmox now refuses such a delete and
    `REMOVE_SECURITY_GROUP` answers `409` ("The security groups of this server have changed") with nothing removed.
  - *A rule made in Proxmox is listed as what it is.* `LIST_RULES` showed every rule as an allow rule: a DROP or
    REJECT read as an opening, a rule switched off as one in force, a macro as "any protocol". Such a rule now
    carries `action`, `enabled: false`, `macro`, `source_port` or `local_ip_prefix`, each only when it applies
    (`docs/api.md`). `UPDATE_RULE` also refuses to edit a rule that is switched off in Proxmox (`409`): the edit
    would have put it in force. The client console does not show the new keys yet; that comes with the console
    change of this release.
  - *An IPv6 remote is refused.* `ADD_RULE` and `UPDATE_RULE` took `remoteIpPrefix: "2001:db8::/32"` and stored
    it. Networks are IPv4 only, and what such a rule does on them was never verified. The answer is now a `400`
    that says so. A rule stored before stays and is listed; delete it.

  Tested against a fake Proxmox and PostgreSQL; nothing of it has run on a site. That Proxmox refuses a delete
  whose digest is stale is from its source (`assert_if_modified`); for a server's own rule list it is not
  lab-verified.

- **Security groups: no server is ever left naming a group that is gone.** Proxmox deletes a group that a VM still
  references and answers 200, and from then on the node that VM runs on applies no firewall change at all, for
  any VM, without an error anyone sees (the firewall spike of this release, line V9: the deleted group's ports
  stayed open on that node and later rule changes there were not applied). The delete now makes sure of it itself.
  - *A delete reads who uses the group, and deletes, holding one lock that every attach takes as well.* The read
    was in the request handler, apart from the delete; an attach landing between the two left the server naming a
    deleted group. Now `pve.Service.DeleteSecurityGroup` reads every VM of the project (servers, images, the
    clones of an image build) and deletes under the provider's group lock; `ADD_SECURITY_GROUP`, a server's create
    and the worker firewall pass reference a group under the same lock and only while it is there. A concurrent
    attach and delete: one wins, never both.
  - *The refusal names every server that uses the group* (`409`, "This security group is in use by servers web,
    db. Detach it first"); before it named one. A VM of the project that cannot be read (its node is down) refuses
    the delete as before, and now also the release of a Kubernetes cluster's group and "Remove the worker
    firewall", which went ahead without it.
  - *A server created with a group that was deleted while its clone ran* is refused and destroyed, where it named
    the missing group.
  - *Project teardown takes every server's and image's reference to the project's groups off first*, then the
    groups' rules, then the groups. A VM that cannot be read stops the teardown before it writes, to be run again.
  - The lock is the provider's firewall lock in the database (`pve-firewall-<service id>`, the one the rule writes
    and the sync take as well), so API replicas share it; a service built without the database (tools, tests)
    holds it in the API process. Tested against a fake Proxmox (loops of 200 and 150 concurrent rounds) and
    PostgreSQL.
