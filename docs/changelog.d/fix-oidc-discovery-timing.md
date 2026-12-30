### Fixed

- OIDC realm discovery now tries all missing realms together within one pass, with each realm keeping its own
  10-second limit and context cancellation; a silent provider holds a pass for at most 10 seconds instead of up to
  30 seconds. Per-realm attempts do not overlap later passes. Tests hold the exact backoff, restart/shortening,
  changed-error log dedupe and zero-wait guard on an isolated fake clock, and the failure log wording now says one
  line per realm each time its error text changes. Refs #721.
