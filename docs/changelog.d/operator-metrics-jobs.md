### Added

- Operator metrics now cover scheduled job runs, failed charge dispatches, durable jobs that wait, run or died, and how
  far each Proxmox provider is metered. Operators can alert before unbilled time is lost. `docs/monitoring.md` says what
  each series means and what to do when it is bad.
