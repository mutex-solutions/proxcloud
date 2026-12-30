### Added

- Added a disabled-by-default public Vault edge for AppRole login and KV reads. It forwards only those requests to a separate portal mTLS listener, never to OpenBao or the general API. No UI, generic proxy, MCP operation or direct backend fallback is provided.
