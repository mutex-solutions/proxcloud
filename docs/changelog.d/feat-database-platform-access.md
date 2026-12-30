### Upgrade notes

- Review **Platform setup → Network → Platform addresses** for each location. ProxCloud initially copies the managed object store's admin sources or, if empty, the seed's API sources. Use only dedicated portal addresses. Do not mix old and new API writers.

### Added

- Restricted managed databases now allow maintenance from the location's platform addresses without customers changing **Allowed CIDRs**. The next sync applies changes, including removals, without changing the chart version. Open databases stay open.
