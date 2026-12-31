## 2026-12-31: Remove leftover SNAT rules on the Proxmox nodes

**What changed:** A script with a systemd timer on each Proxmox node (`installer/playbooks/files/proxcloud-snat-cleanup.py`) compares the SNAT rules of tenant subnets with the SDN file that Proxmox writes. It deletes rules without a line there and extra copies, and ends the connections a removed rule translated. `installer/playbooks/snat-cleanup.yml` installs it from stage 60, `make services` and `make add-node`; other sites install it with one command for each node.

**Why:** Proxmox runs the `post-up` lines again at every SDN apply without `post-down`, so its rules outlive a switched off or deleted subnet. The portal has only the Proxmox API, which cannot remove them.

**Diagrams updated:** none. The script talks to no other component.
