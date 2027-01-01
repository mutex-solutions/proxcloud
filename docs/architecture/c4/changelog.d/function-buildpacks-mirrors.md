## 2026-12-31: Buildpacks image mirrors for Function builds

**What changed:** The release runner can copy the Paketo Jammy Full builder and run image manifests unchanged to public GHCR packages. The platform BOM accepts both linux/amd64 pins together or neither.

**Why:** An installation can keep the exact pair its release qualified without following mutable upstream tags or needing a registry login for these images.

**Diagrams updated:** None. This changes release inputs, not the running services.
