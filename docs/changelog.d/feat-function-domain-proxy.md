### Added

- The public function proxy can serve custom domains: with `FUNCTION_DOMAIN_SNAPSHOT_NAMESPACE` set it reads them, with
  their certificates, from the Secret `sandbox-function-domains` and sends each to its function with the checks of the
  function's public host. Off by default; the managed chart does not set it.

### Fixed

- The public function proxy sends requests only to instances that carry the public mark themselves, also while a
  function that was just made public is still being updated. A request whose client is slow to send its body or to read
  the answer now ends too when its function loses the mark, and no longer keeps the function awake.
- A client that closes its sending side while its request to a function is looked up or waits for an instance no longer
  gets an empty `200` for a request that no instance received. The public and the private proxy close the connection.
