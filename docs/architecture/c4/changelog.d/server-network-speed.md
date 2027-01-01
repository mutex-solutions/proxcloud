## 2026-12-31: Proxmox network speed by flavor

The flavor catalog keeps the last managed speed for deleted slugs still tagged on VMs. The Proxmox service reads policy before creating, importing, attaching or resizing cards. Server rows record rates in force, not requested settings. The minute sampler only reads, and neither billing attributes nor job types change.

Overrides are scoped to provider, project and VM UUID. Override writes and full sync repairs share server admission with customer actions and migrations. Returning to the flavor removes an override only after Proxmox verifies the inherited rate. Full sync forgets overrides after proving VM absence or replacement; project teardown removes the project's overrides.
