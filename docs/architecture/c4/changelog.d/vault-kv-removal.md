## 2026-12-31: Confirmed Vault KV removal

- Route one-version destruction through a fixed private KV admin role. Whole-path removal uses only the service provisioner after the regional journal records the stamped item identity. Release the quota slot only after OpenBao confirms metadata absence. The regional maintenance pass finishes an interrupted removal from its journal entry, next to interrupted login changes; before, such an entry kept the region closed.
