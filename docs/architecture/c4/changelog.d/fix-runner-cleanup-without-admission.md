## 2026-12-31: Runner cleanup without site admission

- What: `runnerRegistrarScope` resolves the registration of a VM in `REMOVING` with the removal grant, as it does for a draining pool. `ConfigureRunnerCleanup` starts the runner controller with a gate that has no sites when pools exist but no site record is admitted.
- Why: an expired site record or a disabled project stopped deadlines and deregistration together with new work, so VMs ran past their deadline and project deletion stayed blocked.
