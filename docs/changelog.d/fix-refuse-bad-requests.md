### Fixed

- **A request that cannot be read changes nothing.** Renaming a project with a broken or empty body answered `200` and
  stored an empty name. The routes for projects, organizations, roles, members, invitations, single sign-on, sandbox
  keys and personal tokens now answer `400` to a body that is not valid JSON or has a value of the wrong type. A
  personal token was made with full access, or without an end, when `scope` or `expiresInDays` had the wrong type.
- **Names are checked.** The name of a project or an organization has 1 to 255 characters on one line, without control
  characters, in the customer API, the operator console and the Admin API. Spaces around it are cut. Names of only
  spaces were stored, and a NUL character answered `500`. Both are a `400` now.
- **A broken id in a URL** (a NUL or a byte that is not UTF-8) answers `404` or `400`. It answered `503` "try again".
- **An S3 access key keeps its secret when its name is used again.** Creating a second key with the same name replaced
  the secret of the first, so an application that used it stopped. The create now answers `409` and names the key.
  Rotate a key to get a new secret.
