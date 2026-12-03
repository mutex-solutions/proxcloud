### Fixed

- *Tests.* CI checks what the consoles' entrypoint of #580 writes (#624, `EntrypointTests` in
  `web/tests/test_runtime_baseline.py`, in the installer job; no product code). It runs `web/docker-entrypoint.sh`
  for both consoles with nginx replaced by a no-op and a quote, a backslash, `<` and a newline in the API URL, the
  issuer and the client id: `config.js` must read back as the same strings (control characters dropped) with no `<`
  in it, and `security-headers.conf` must hold `nosniff`, `X-Frame-Options: DENY` and a policy whose `script-src` has
  no `'unsafe-inline'` or `'unsafe-eval'`, with the API origin and a valid `PROXCLOUD_CSP_CONNECT_SRC` source in
  `connect-src`, and nothing of a hostile issuer or of a refused extra source anywhere. Before, removing the policy's
  `add_header` line or the escaping in `js_string` left every CI check green. With either removed the test fails.
