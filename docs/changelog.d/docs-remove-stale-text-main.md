### Fixed

- **The customer docs page of the Functions API no longer says that public URLs are not offered**
  (#741, `web/client/src/docs/content/api/functions.md`; text only). Its error table and `docs/managed-functions.md` say
  otherwise: `exposure: "public"` and `publicRateLimit` are refused with `400` only where the operator offers no public
  endpoint to the project, and where one is offered this release serves the function on no public address yet. The
  page now says both.
