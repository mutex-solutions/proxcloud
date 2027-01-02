### Fixed

- **Function builds after a lost sandbox machine.** A build whose sandbox machine died while the cluster still answered stayed open without end: no other build started at that location, and the project could not be deleted. It now ends at most 35 minutes after its start, its pod is deleted and the build is tried again. Time in which the machine did not answer is no longer charged. Attempts that are stuck now end after the upgrade.
- **Function builds that need too much disk.** A build over its own disk limit was run, and charged, up to three times and ended with "build attempt failed". It now ends after the first attempt and says that it needed more disk space than a build may use. The limits are in the Functions guide.
- **Function builds stopped by the operator.** A running build that stopped because its build method was switched off gave no reason, and a function without an image went on showing `BUILDING`. Both now say that the build was stopped and how to request it again.
- **Saving a function with a source** on a slow location no longer holds up the builds of other projects.
