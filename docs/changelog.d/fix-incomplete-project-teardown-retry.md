### Fixed

- Project teardown now retries after a provider interruption: 10 minutes, then 30 minutes, then hourly. The `project_deletion_incomplete` log gives the next attempt time or says when operator action is needed. An Admin API delete can retry sooner without repeating the final charge.
