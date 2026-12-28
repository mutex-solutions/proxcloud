### Changed

- Update Kamaji and its CRDs on the managed Kubernetes platform to `26.12.5-edge`. From `26.12.4-edge`, only the Kamaji controller is expected to roll once. Tenant API servers and konnectivity agents stay up; cluster creation, changes, scaling and deletion pause during takeover.
