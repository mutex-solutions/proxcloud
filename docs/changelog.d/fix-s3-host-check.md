### Fixed

- **The installation API now rejects an invalid S3 gateway host before a run creates machines**
  (`internal/platformlife/objectstore_gateway_values.go`). A save returns `400` and names the required form,
  `s3.<site domain>`. The API also checks that gateway admin sources use IPv4 prefixes from `/8` through `/32`.
  Older installations can keep these settings when you edit other fields or remove the platform.
