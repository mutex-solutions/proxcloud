### Changed

- The platform's Proxmox provider moves to build `v0.9.2-pc.6`, which can place a control plane of three machines on three nodes with local templates. An installed platform gets it with the upgrade (row `images.capmox`). The choice of three nodes stays off until the release also pins cluster chart `0.3.5` or newer.
- The sandbox chart entry of the platform BOM accepts an in-place upgrade from `0.3.0`.
