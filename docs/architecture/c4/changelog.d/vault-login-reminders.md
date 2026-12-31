## 2026-12-31: deliver Vault application login expiry reminders

**What changed:** The mail outbox has a fifth kind, `vault-login-expiry/v1`, and the constraint `mail_outbox_family_v4`. The hourly maintenance job `vaultReminders` queues one message for each credential, threshold and Vault administrator of the project, and delivers this kind alone through the mail server of the portal. Before each send it reads the login, the project and the membership again.

**Why:** A SecretID cannot be renewed, so an expiry nobody noticed stops a workload. The durable outbox gives each recipient one message for each threshold over restarts and several replicas. The other queued kinds keep waiting for their own rollout.

**Diagrams updated:** none. Updated the code view.
