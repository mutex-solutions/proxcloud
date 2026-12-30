### Added

- `/openapi.json` now gives the customer billing-profile and bill read routes their response shapes: billing-profile
  list, countries, summary, payment-restricted state and identity validation, plus invoice gateways, bill list and
  detail, cost overview and the PDF statement download. The list routes declare their offset or cursor paging query
  parameters, and the statement documents its binary PDF response. See #1045 (`internal/server/openapi.json`).
