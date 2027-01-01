### Fixed

- Retained sandbox discards remain retryable after snapshot cleanup fails or the portal restarts. A successful discard archives the snapshot's storage charge before removing the paused record.
- Function reconciliation keeps instances that become ready between the deployment list and the status check. It postpones scale-down when the status cannot be confirmed.
- Registry image cleanup now waits for a complete, matching repository tag list before deleting manifests by digest.
