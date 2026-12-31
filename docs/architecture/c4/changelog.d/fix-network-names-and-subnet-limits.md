## 2026-12-31: Keep the owner of a network whatever its name, and split long isolation rules

**What changed:** The alias of a vnet holds a name that Proxmox would refuse or lose in base64url, behind a second colon (`VnetAlias`). The sync and a project's teardown write the marker back on a vnet that lost it, when a NETWORK row of the project names that vnet, its zone and one of its subnets (`RestoreNetworkOwners`). The apply guard no longer takes a staged alias for somebody's edit. An isolation rule with a source or dest over 512 characters is written as several rules (`splitRules`).

**Why:** Proxmox checks an alias again each time it reads its file, as bytes, and drops one with a letter outside ASCII. The alias is the only owner marker a vnet has. Proxmox also refuses a firewall rule with a longer source or dest, which stopped every network change of a project with more than about 32 subnets.

**Diagrams updated:** none.
