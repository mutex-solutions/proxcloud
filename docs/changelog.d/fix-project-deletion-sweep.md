### Fixed

- A slow project deletion no longer makes newly due projects wait for the whole sweep to finish. While a slot is free, the sweep checks for more projects every 30 seconds. The API logs the project ID when a teardown takes more than 10 minutes.
- Scheduled and manual deletion sweeps cannot overlap, even when a teardown outlasts the scheduler deadline or the database restarts. The `run-project-deletion` debug trigger now requires an operator console bearer with `admin:project:delete`.
- A project whose deletion is cancelled and scheduled again while a sweep runs keeps its new 5-minute grace period and is billed up to the new stop time.
