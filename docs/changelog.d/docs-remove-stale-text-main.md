### Fixed

- **The customer docs page of the Functions API no longer calls the function's URL itself not offered** (#741,
  `web/client/src/docs/content/api/functions.md`; text only). Every function has an internal HTTPS URL. What this
  release does not offer is a public endpoint: the page says public endpoints are not offered yet, and that
  `exposure: "public"` and `publicRateLimit` are refused with `400`, as its error table says.
