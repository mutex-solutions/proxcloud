## 2026-12-31: App server waits and address ownership

The app runner keeps a suspended step on hold until its server resumes and checkpoints a separate, bounded wait for server locks. The services sync binds recovered NIC allocations to the server row after checking the VM UUID and address again. Quota, reverse names and Proxmox traffic metering use that row to distinguish servers that shared a VM number at different times. The meter samples each public tap once.
