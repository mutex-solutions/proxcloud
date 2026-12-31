### Fixed

- Physical servers: the install engine no longer switches a machine back on that somebody has switched off. Before, a new
  machine that was on at its enrollment could not be prepared, a rented server that its customer shut down from inside
  started again, and so did one that took longer than a minute to shut down for a suspended project. A rented server
  that loses its power now stays off until its customer or its BIOS setting starts it. This needs version
  `0.1.1` of the engine's chart, or the new files of its Compose package and a restart of the conductor.
- Physical servers: when a machine hangs in its start after a BIOS change, the portal asks the engine to stop, and the
  reason of the quarantine says how to get the machine back. Before, it only asked to switch the machine off, and every
  release ended in quarantine again.
- Physical servers: after an installation from a customer's ISO, a Lenovo server follows its own UEFI boot order. Before,
  the portal set its general disk entry, which can end in endless restarts.
