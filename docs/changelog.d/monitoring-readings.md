### Fixed

- Project scrapes now report worker targets for fixed-size and autoscaled Kubernetes groups. Server CPU, memory and uptime recover after transient sample-storage setup failures without an API restart.
- The waiting-job alert now counts time since a reclaimable job's lease expired, without changing queue state counts.
