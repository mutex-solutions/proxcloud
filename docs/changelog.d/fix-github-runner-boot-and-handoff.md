### Fixed

- GitHub runner VMs never started: a pool showed no runner online, and each slot stayed taken for hours. The portal wrote
  the firewall rules of the VM in the wrong order for Proxmox and then refused its own result. It now writes them in the
  order that Proxmox keeps, and finishes a setup that was interrupted.
- A runner VM could power off without a job because it read its credential before Proxmox had written it. The file now
  appears only when it is complete.
- The test of the GitHub runner image passed when the VM powered off, also when it had read nothing. It now needs the
  sign that the test job was read. **A runner image built before this change does not give that sign and fails its smoke
  test with `runner_canary_unread`: build, export and approve a new one.**
- A runner VM that was ready was thrown away when GitHub did not accept a new registration token at once. The portal now
  tries that one request again, up to three times. No other request to GitHub is repeated.
- **After an upgrade from 0.20.0-rc.1, have each runner pool drained once and then resumed.** A VM that rc.1 prepared keeps
  its rules in the wrong order and cannot start. The drain replaces it at once; otherwise its slot stays taken until its
  deadline, five hours or more after it was reserved.
