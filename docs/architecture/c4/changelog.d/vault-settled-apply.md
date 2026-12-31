## 2026-12-31: Runs on a platform with a Vault

**What changed:** `Installation.vaultHeld` decides whether settings and an Apply may go on beside a recorded Vault: only once its onboarding is `running`. `Store.Update` and `Store.StartRun` also refuse while the job record has an open recovery. A run compares the volumes of the namespace `vault` with the record in its first stage and again before the workload's components, keeps the provider ID in the registration stage, and may change only the chart version of the Vault component. It changes that only when the voter's pod runs the new StatefulSet revision.

**Why:** Every save and every run was refused as soon as a Vault was recorded, so an operator could not add a machine or upgrade. The chart updates the voter only when its pod is deleted, so a finished sync does not prove which version runs.

**Diagrams updated:** none.
