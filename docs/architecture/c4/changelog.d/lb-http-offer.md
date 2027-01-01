## 2026-12-31: Open the Proxmox HTTP routing offer

The existing operator offer route writes only `config.lbHttpRouting` for this opt-in, under the provider row lock. It requires `admin:service:manage`, audits the boolean change and uses the credential-free provider response. Missing stays off; closing an enabled offer stores `false` so discovery on that compute service can still advertise policy removal to authorized project managers. No change to cluster routing, metering or the appliance apply path.

**C4 updated:** `c3-components.md` (provider offers).
