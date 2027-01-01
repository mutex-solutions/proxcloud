### Fixed

- The installer now lets chrony on the management servers step the clock at any time, not only just after it starts, and
  adds the time servers of the new `mgmt.ntp_servers` setting. A management VM that was paused is corrected within minutes
  instead of staying behind, which on a highly available site stopped sign-in.
- Preflight names a management server whose clock is not synchronised and says how to repair it.
  With `mgmt.ha` on it refuses the run, an upgrade too, until the clocks are right; otherwise it warns. **Before the
  upgrade of a highly available site**, look at `chronyc tracking` on each management server ([Time](installer/ha-inventory.md#time)).
