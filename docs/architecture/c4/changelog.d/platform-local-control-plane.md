## 2026-12-30: Local control plane templates (refs #1225)

**What changed**
- Platform lifecycle checks the seed chart and provider image by version and digest before rendering a three-host
  control plane. KubeadmControlPlane still owns one machine template. Its annotation maps hosts to local VMIDs;
  CAPMOX reserves a host before cloning and gives cloud-init its zone. The BOM enables it with cluster chart 0.3.5.

**Why**
- A single source template cannot clone to another host's local disks. The provider must choose a matching source
  and destination and must not place another member of the same template generation on an occupied host.

**Diagrams updated:** None. The controllers, ownership and communication paths are unchanged.
