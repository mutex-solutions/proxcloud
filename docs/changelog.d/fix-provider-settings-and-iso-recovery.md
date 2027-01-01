### Fixed

- Operators can write off an ISO copy stuck in Checking after its original storage is lost, including when its storage node has been removed from the cluster. The upload hold and quota are released once storage loss is confirmed and the copy and staging holds are settled. No file is deleted.
- Servers show Eject ISO only when a disc is attached or still reserved for that server.
- The ISO setup guide identifies the CAPI token for a portal-installed platform; the GPU quota guide explains what happens to cluster claims if their provider is removed.
- Store settings remain editable after a completed Remove when the next apply fails before it reaches the stores.
- Kubernetes provider diagnostics point to the maintenance job, provider version and patch permission. Tenant path tests explain when source allow-lists can cause timeouts, and the operator guide explains how to clear the advertised address after rollback.
