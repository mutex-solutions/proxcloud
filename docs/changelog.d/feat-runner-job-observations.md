### Added

- **GitHub runner pools show what their jobs did.** The latest jobs list the result, a link to the run, the wait in GitHub's queue and the VM's disk I/O. A value that was not measured is shown as unknown, not as zero.
- A runner pool shows its starting, idle, busy and removing VMs and why it gets no more: the pool's maximum, host CPU or memory, runner storage or the site's limit. The card links to the project's bill, which lists job minutes and standby separately.
