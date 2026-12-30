### Fixed

- Database autoscaling now rechecks whether it is enabled before changing CPU, memory or storage. A tick that finds autoscaling off also skips pending volume-claim repairs.
- MySQL autoscaling no longer stores a larger, billable size if the database moves to a chart that cannot expand its volumes before the tick writes the change. See #1319.
