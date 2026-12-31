### Changed

- The registry operator guide describes the life cycle rules, mirrors and image reports that projects get (refs #1531)
  instead of saying none of it exists: what the rules do (off until the customer saves them or adds a mirror, first run an
  hour after a change, then daily, tags only, needs registry chart 0.3.0), `spec.registry.mirrors` with each switch and its default,
  the `registry-mirror-egress` Check row, and customer sections on the **Life cycle** and **Mirrors** tabs and on image
  reports. docs/api.md documents the lifecycle, lifecycle/preview, lifecycle/runs, mirrors and image-report routes.
