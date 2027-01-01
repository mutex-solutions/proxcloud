### Fixed

- A sandbox can no longer fill the disk of a machine that other customers share. Each sandbox may write 10 GiB (its
  template's image does not count) and reserves 1 GiB. One that writes more is stopped: the console shows it as ended
  with the reason for about 10 minutes, the API and the E2B API answer 404 with the same reason, and billing stops at
  that moment. Before, a sandbox whose pod had failed stayed "running" and was billed until its time limit.
  The limit applies to sandboxes started after the upgrade; those already running go on without it until they end.
- A sandbox snapshot whose files unpack to more than 20 GiB is refused with a clear message, and the sandbox runs on.
  Before, a small archive could unpack to hundreds of GiB on a shared sandbox machine.
- A named snapshot keeps its CPU, memory and GPU size when a new capture under its name fails. Before, a sandbox started
  from it took the size of the sandbox whose capture had failed.
