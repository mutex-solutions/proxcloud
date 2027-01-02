### Fixed

- **A failed GPU server create no longer keeps its GPUs.** Every create that failed after its first attempt kept its physical cards and the project's GPU quota for good, even when the VM was gone. The cards now go back at once when no VM can have them. Otherwise the maintenance job `gpuQuotaHolds` releases them when Proxmox VE shows that the VM is gone. **Nothing has to be done after the upgrade**: holds from an earlier release go with the first runs of the job. One that it cannot release is in the log with its node and VM number; see [GPU quota claims](../gpu-quota-claims.md).
