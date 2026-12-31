## 2026-12-31: Private Vault certificates are renewed by an operator

**What changed:** `VaultJobs.RenewCertificates` signs new certificates for the voters, the private edge and the portal with the kept authorities. The portal's one is part of the workload record, so the logins and the evidence material that are bound to that record are sealed again in the same commit, with the code that a restore uses. The others stay in the sealed set until the Secrets are written and the pods have restarted: the edge by its Deployment, the voters by the restart that exists. An annotation on the pod templates says which certificates a pod has.

**Why:** The certificates last two years and nothing renewed them. After their end the portal refuses its own identity and the edge refuses the voters. Then there is no word of the active voter, so the restart goes by the readiness of the pods and the disruption budget.

**Diagrams updated:** none. Updated the code view.
