### Fixed

- **Bill charges with missing conversion details stay pending** (#1071, refs #890,
  `internal/platform/payment/collect.go`,
  `internal/platform/payment/scanner.go`). A missing charge currency or a missing or nonpositive rate when
  conversion is required leaves the charge pending with the reason recorded. Same-currency charges do not need a rate.
