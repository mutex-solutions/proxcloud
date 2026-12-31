## 2026-12-31: Runner pools drain without GitHub and across provider changes

- What: two confirmations that the App installation or the scale set is gone let the runtime free a slot on the proof of the Proxmox host alone. A scale set counts as deleted when its ID is not found and the list of its runner group lacks it. `reconcileRunnerVM` refuses only clone, boot and registration after a change of the provider's stored connection; stop and delete prove the cluster's root certificate, the build name and the VM's UUID through the new one. Site records are admitted one by one.
- Why: each of these cases held the slots, the quota and the deletion of a project for ever, or closed a provider that had no fault.
