### Added

- GitHub runner pools now have a standby price. While a pool is active, its idle target is billed like servers of the same size. Standby stops when the pool drains, when its VMs fail to start three times in a row, and when the site has no room for the pool for five minutes. The reserved maximum still costs nothing.
- The default price plan has rules for runner standby (the server's rates) and for runner job minutes (the sandbox's rates). A site that already has a price plan must [add the two rules by hand](../github-runners.md#standby-and-job-prices); until then runner pools are free.
