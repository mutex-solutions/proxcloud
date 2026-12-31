### Fixed

- Reading one Proxmox security group now distinguishes current firewall rules from a cached snapshot. Check `data.securityGroup.rulesReadback` before using the list to plan edits. A failed read is not an empty group.
