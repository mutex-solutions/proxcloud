## 2026-12-31: Disk copies that lose an answer

- The migration worker (level 13) keeps a job while Proxmox does not answer, instead of ending it in `attention`.
- `pve.Staging` settles a create, tag, copy or remove request without a task ID from the active tasks, the VM and the store. It records the outcome and removes nothing.
- The hourly pass of the worker observes copies in `attention` without a result, so they stop blocking their storage.

Updated: `c4-code.md`.
