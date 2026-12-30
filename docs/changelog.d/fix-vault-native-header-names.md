### Fixed

- The private Vault listener rejects cookie, authorization, upgrade and content-encoding headers by name,
  including empty headers, without reading their values.
