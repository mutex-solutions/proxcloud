## 2026-12-03: CI runs the console entrypoint with hostile values (refs #580, test harness, no new element)

**What changed:** no container, component, relation or behaviour of the product. `web/tests/test_runtime_baseline.py`
gained `EntrypointTests`: it runs `web/docker-entrypoint.sh` with its two output folders moved to a scratch folder
and `nginx` a no-op on `PATH`, for `PROXCLOUD_APP=client` and `admin`, with a quote, a backslash, `<` and a newline in
the API URL, the issuer and the client id. It reads `config.js` back as JSON and checks `security-headers.conf`:
`nosniff`, `X-Frame-Options: DENY`, the policy's `script-src` with no `'unsafe-inline'` or `'unsafe-eval'`, and nothing
of a hostile issuer or of a refused `PROXCLOUD_CSP_CONNECT_SRC` source in the file. The installer job already runs this
file.

**Why:** nothing in CI exercised #580's browser hardening. Removing the policy's `add_header` line or the escaping in
`js_string` left every check green, and `web/test-public-file-modes.sh` needs the built images and is not in CI.

**Diagrams updated:** none.
