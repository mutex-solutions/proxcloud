### Added

- The [project metrics](docs/api.md#project-metrics) scrape also gives the CPU use, vCPUs, memory and uptime of running servers, at most about a minute old. The figures come from the state sync that runs each minute, so they need the scheduled jobs and add no call to Proxmox. Metering and charges do not depend on them.
