### Fixed

- A platform upgrade no longer waits without a reason, or without a way out, when the `system` machines are full:
  - The plan and the first stage refuse an upgrade (`capacity_short`) while no `system` machine has room for a pod that the upgrade starts beside the running one. The message says how much is missing.
  - A run that waits for a component names the pod that no machine has room for, what is short, and what to do.
  - An upgrade that has started takes more `system` machines, also on another Proxmox node: cancel the run, add the machine in the settings, save and press **Retry**.
  - The preparation of a managed Vault is refused when it would leave less than 110m of CPU and 256 MiB of memory for such a pod. A Vault that runs is not affected.
