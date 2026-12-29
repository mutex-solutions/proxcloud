### Fixed

- During a rolling upgrade, an older API worker now gives a job back if it finds a payload version or field it does not know. A newer worker can take the job without losing a retry. If no worker can read it within 24 hours of creation, the job stops with `newer_worker_timeout`. Malformed jobs still fail immediately.
