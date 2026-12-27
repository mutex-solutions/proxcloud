### Fixed

- A Kubernetes upgrade could stay at “Updating” after a restart. The workers kept the old version and no data was lost. On platforms built by the portal, the upgrade now resumes automatically when the provider misses the control plane's version change.
