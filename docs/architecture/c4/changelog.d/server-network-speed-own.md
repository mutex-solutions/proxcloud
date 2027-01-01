## 2026-12-31: Per-server network speed overrides

- Operator routes store network speed policy by provider, project, and VM UUID. Writes share server admission with customer actions, and restoring inheritance removes an override only after Proxmox confirms the inherited rate.
- Sync applies deferred overrides and removes records only after VM absence or replacement is proved. Project teardown removes records by project.
