### Fixed

- **Finished jobs of the other kinds leave the job queue after 7 days.** Nothing deleted a finished turn of a coding task, a
  server create or a power action, also after its project was deleted. The maintenance job `jobCleanup`, which deletes finished
  charges, now deletes these too, and its first run after the upgrade deletes the old ones. Jobs that gave up stay for you to
  look at, and so do finished updates of sandbox templates, which the next update reads.
