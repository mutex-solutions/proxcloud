### Added

- `/openapi.json` now gives the remaining customer account, billing-profile write, payment, card, credit/collect
  transaction, savings, promotion, pricing, order and billing-configuration routes their concrete request and response
  shapes, cursor/offset paging parameters, binary download responses and runtime statuses such as `202` billing-profile
  deletion, `204` card deletion and the `501` validation-provider refusal. Monetary fields are typed as the handlers
  encode them (JSON numbers or decimal strings). See #1045 (`internal/server/openapi.json`).
