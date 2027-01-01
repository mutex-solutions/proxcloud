## 2026-12-31: Check network separation before accepting a peering

Under the SDN lock, the project API now checks each location for an existing datacenter firewall rule between the two authorized networks. It uses the same check after removing the peering rule. The provider view reports withdrawal failures from the same database snapshot as the live count, without exposing rule contents to projects.
