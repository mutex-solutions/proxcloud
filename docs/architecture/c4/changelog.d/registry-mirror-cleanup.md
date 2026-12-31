## 2026-12-31: registry mirror cleanup

The registry Application never prunes, so a platform run with mirrors off now removes the mirror worker's Deployment,
Service and network policy itself, once the Application no longer renders them.
