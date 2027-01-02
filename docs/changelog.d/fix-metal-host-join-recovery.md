### Fixed

- Interrupted server tests now tell operators which leftovers need ownership checks before manual removal. The installer warns when a failed join leaves an even cluster without its QDevice. Interrupted joins can resume or finish cancellation after the original member leaves the cluster, and a join lock timeout no longer skips revoking temporary access.
