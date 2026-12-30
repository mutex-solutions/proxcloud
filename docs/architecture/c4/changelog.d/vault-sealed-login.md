## 2026-12-30: Installation-derived Vault provisioner login

**What changed:** The platform store binds private TLS and AppRole material to a recorded installation, seal and disk. Project integrations can run an audited callback with the live-identity-checked client and a short-lived provisioner token. Maintenance integrations can open the TLS identity alone.

**Why:** Neither a provider document nor caller-supplied connection settings may redirect privileged credentials to another cluster. An existing or partial enrollment must not silently rotate credentials.

**Diagrams updated:** none; updated the code view.
