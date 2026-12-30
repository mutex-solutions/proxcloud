### Fixed

- The customer OpenAPI document now describes the project cloud create, detail, delete, action, DNS record and
  upload responses (refs #1045). It distinguishes a queued create that returns a resource row from a bodyless
  delete, provider-specific action results from direct rows, and a bucket upload's `204` from a server disk
  upload's receipt. Runtime behavior is unchanged.
