## 2026-12-31: Stage A Metal port VM

The Proxmox provider keeps port VMs outside project pools. The Metal store binds the provider, cluster, assignment, VM identity and owned volumes to the address reservation before first boot. A retry cannot adopt a VM by tag. A clone that fails before it is recorded is removed by the exact name of that attempt, and a repeated delete finishes once the recorded VM and its volumes are proven absent. Retirement cannot release the address while the identity remains.

The provider checks both configuration views, the guest's traffic-control rules and the project firewall before linking the wire to the customer VNet. The calling controller must serialize lease changes and verify the live node guard and site qualification. No install network, power control of physical machines or new API route is included.
