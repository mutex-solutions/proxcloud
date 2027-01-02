## 2026-12-31: Headscale appliance maintenance

Certificate-only apply updates Caddy without changing sign-in, routes or database state. It loads a content-addressed certificate pair and checks the locally served TLS chain before confirming delivery. The appliance keeps its previous good pair if validation or verification fails.

A persistent guest timer checks dashboard API key age and rotates the key using Headscale's local CLI. It verifies an authenticated dashboard read before expiring the prior credential. Headscale starts only with data marked for the pinned version; these checks do not migrate data or add portal jobs.
