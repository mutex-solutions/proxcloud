### Added

- The customer OpenAPI document describes bare affiliate responses, the empty `404` for an unknown referral,
  and the `501` Web SSO callback. Card and deposit confirmations require the customer's billing permission
  and return `{}` on success, not a redirect. Refs #1045.
