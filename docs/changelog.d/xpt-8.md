### Added

- A released public address whose reverse name stands in a reverse zone of the portal goes back to the pool only when the public DNS
  no longer answers with that name. The release itself never waits, a held address costs nothing and is in no quota, and no other
  customer gets it meanwhile. A Proxmox provider cannot be deleted while it has such addresses. Addresses without such a name are
  free at once, as before.
