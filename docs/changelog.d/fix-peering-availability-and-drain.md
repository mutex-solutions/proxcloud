### Fixed

- The network peering card distinguishes the saved switch from provider availability. A disabled Proxmox provider cannot switch peering on, but operators can still switch it off or drain it.
- Peering settings and drain requests report success once saved. If the follow-up read fails, the response omits live tunnel data and asks operators to refresh the status.
