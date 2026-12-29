### Fixed

- Restricted managed databases of disabled projects now follow changes to **Platform addresses** too, including removals. So do databases on a location that no longer offers them. The services sync changes only the allowed sources and restarts nothing.
- The update of **Platform addresses** on managed databases and Kubernetes clusters works on a management cluster with more than 8 MiB of them, and one that hangs no longer uses up the services sync.
