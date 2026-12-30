### Fixed

- A cheaper hourly or minute price no longer stops charges or the forecast on a fixed-size resource (#1235,
  `internal/platform/pricing/bill_build.go`, `internal/platform/billing/forecast.go`). New bills count the remaining
  units at the new price, up to the usual unit limit. Bills already open keep their previous calculation.
