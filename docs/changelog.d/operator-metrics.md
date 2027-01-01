### Added

- Operators can scrape each API replica with Prometheus on a separate bearer-protected port with optional TLS.
  The metrics cover API requests, PostgreSQL availability and pool use, Proxmox and Kubernetes calls, and the Go
  process. The listener is off by default. See `docs/monitoring.md` for setup.
