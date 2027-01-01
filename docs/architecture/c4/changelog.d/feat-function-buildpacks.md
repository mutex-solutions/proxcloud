## 2026-12-31: Buildpacks for functions without a Dockerfile

**What changed:** The Functions API advertises Buildpacks per project and sandbox after checking read permission, site consent, the paired registry and the installed BOM's image pins against the isolation probe. Dispatch checks live isolation and capacity. In the existing gVisor build pod, a non-root creator builds a local OCI image from the staged source and a mirrored run image. Only the fetch container sees the archive link and only the push container sees the registry login.

**Why:** Both build methods use the same queue, network policy, usage meter and digest-based rollout. The installed release selects the Buildpacks images, not the repository or the latest portal version.

**Diagrams updated:** None. The C2 trust boundaries and C3 component descriptions cover the new build method.
