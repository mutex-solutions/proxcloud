### Added

- `/openapi.json` now explicitly identifies customer writes that take no request body and distinguishes bodyless responses from JSON, downloads, event streams and WebSocket upgrades. Tests check that every customer write and successful response documents its body or its absence. See #1045.
