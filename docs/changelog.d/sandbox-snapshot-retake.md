### Fixed

- Starting a sandbox from a named snapshot now waits up to 60 seconds for a replacement. If the capture fails or no assembly pod appears, the previous image and size remain available.
- Sandbox creates from snapshots and project templates now return `429` when over quota, including when the cluster still counts a sandbox that was just deleted, instead of holding an unused image reference and asking for operator recovery.
