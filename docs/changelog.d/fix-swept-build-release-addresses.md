### Fixed

- **Proxmox: the address of an unfinished server the sync destroyed is freed right after the destroy** (#635, refs #583,
  `internal/cloud/pve/building.go`, `internal/cloud/syncjob/job.go`). The services sync freed the addresses of the
  build-named VMs it destroyed only after its whole sweep, on the project's sync context, by service and vmid. When
  that context ended after a destroy (the 5-minute bound of a project's sync, the run limit, or the 30 s a shutdown
  gives the scheduler), the release failed and nothing freed the allocation later: the VM was gone and never had a
  row, so the orphan pass of the state sampler flagged the address as unknown every minute and skipped that project's
  floating IP rows. A vmid freed early in a long sweep could also belong to a new create by the time of the release,
  which then freed that create's address. `RemoveStaleBuilds` now calls the sync right after each destroy it
  confirmed; the release runs on its own context (30 s, not ended with the sync's) and frees only the project's
  allocations of that vmid made before the destroy began. Checked with a fake Proxmox API against PostgreSQL
  (`TestSweptBuildAddressesFreedRightAfterTheDestroy`): a sync context cancelled right after the destroy, and an
  allocation for the same vmid made after the destroy. Both subtests fail on the previous `main`. Not verified on a
  lab.
