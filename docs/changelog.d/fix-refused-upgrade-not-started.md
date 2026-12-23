### Fixed

- **A platform upgrade that is refused at its first check no longer counts as started.** When a run was started by the API although the plan refused it, or
  the site changed in between, stage 1 refused it (for example `etcd.members`: too few `kamaji` machines) but the record said that the upgrade was in
  progress. Every apply then continued the upgrade, and stage 7 refused the machines that the first check had asked for. Now the
  installation goes back to the phase it had, and an apply on the installed release adds the machines. A Retry of an upgrade that had changed
  something still continues it.
