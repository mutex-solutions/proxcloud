## 2026-12-27: Project certificates on a cluster's load balancer

**What changed**
- The portal reads `proxcloud.io/lb-certificate` on a Service. Gateway Fabric puts it there from the Gateway's
  infrastructure annotations. The cluster credential selects the project. The key goes only to the appliances.
- The gateway state records which Services name each id, including while the first certificate is being issued.
  The balancer records desired Services per id in `cluster.projectCerts`. New TLS ports stay closed
  if the change cannot be applied.
- One rule hands out the balancer's room, the 16 certificates and the 45 KiB config (`lbClusterRoom`,
  `lbClusterTurns`): Services that serve as they serve, then their changes, then Services without an address.
  The PUT (`lbClusterAdmit`) and the pass (`lbClusterDesired`) both use it, under one lock per cluster
  (`lbClusterRoomLock`), and a pass that is late for its state changes nothing. The gateway no longer counts
  certificates by a Service's place in the request. Each appliance records confirmed files by Service and port in `tlsBindings`.
  After expiry it can reuse those files even if they came from a Secret. Before a reload the portal records new users in
  `pendingProjectCerts`, so a lost reply cannot hide a Service or allow deletion before detach.

**Why**
- Both limits were handed out by position, and the PUT guessed what the pass would do. At a limit a change of
  one Service could take the listener and the address of another.
- A cluster can use a project certificate and follow renewals without copying a key or updating its controller.
  A delete must see the reference even between the controller's request and the first listener save.

**Diagrams updated:** `c4-code.md` (`lbgw.CertificateIDs`, `Handler.lbClusterProjectCerts` and `lbClusterRoom`).

**Files:** `internal/cloud/lbgw/{gateway,store,tls}.go`, `internal/platform/project/cloud_lb_{cluster_tls,cluster_pve,pair_pve,certs}.go`.
