### Added

The Functions build worker can run the approved Buildpacks recipe without a Docker daemon. It builds in gVisor, publishes through the existing scoped registry push, and includes run-image and creator stages in bounded, redacted build logs. Dockerfile builds are unchanged.
