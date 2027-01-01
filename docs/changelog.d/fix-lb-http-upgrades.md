### Fixed

- The console can manage retained load balancers after their provider is detached. It keeps showing whether the last rule or cookie removal has taken effect after you reopen the page.
- The HTTP rule editor now warns that adding the first rule overwrites `X-Forwarded-Proto` with `http` for all forwarded requests, including those to the default pool. If a proxy terminates TLS, connect it to an HTTPS listener to preserve `https`.
- Certificate warnings now distinguish a store read failure from a certificate that the portal cannot open, instead of blaming the appliance. They include the certificate ID when known.
- OpenAPI accepts the same empty protocol, algorithm and health check defaults as the server in `UPDATE_CONFIG` writes. The saved configuration and `expected` still use the values read from the server.
