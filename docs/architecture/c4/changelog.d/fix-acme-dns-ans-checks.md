## 2026-12-03: Compose TLS mode `acme-dns-cloudflare` may skip the authoritative name server look-up (#647, deployment, no new element)

**What changed:** no container, component or relation. In the one-host Compose install (`deploy/compose`),
`traefik-acme-dns-cloudflare` runs with
`--certificatesresolvers.le.acme.dnschallenge.propagation.disableanschecks=${ACME_DNS_DISABLE_ANS_CHECKS:-false}`
and `--certificatesresolvers.le.acme.dnschallenge.propagation.delaybeforechecks=${ACME_DNS_DELAY_BEFORE_CHECKS:-0s}`.
`proxcloud-up.sh install --acme-dns-disable-ans-checks` writes `true` and `60s` to `.env` (kept by a re-run and by
`upgrade`, `--no-acme-dns-disable-ans-checks` writes `false` and `0s`). The README lists the zone's authoritative
name servers (port 53) among the outbound needs of the mode, beside `1.1.1.1` and `1.0.0.1`. Tests:
`deploy/tests/test_compose_production.py`.

**Why:** with the look-up on, the host must reach the zone's authoritative name servers directly, with queries that
ask for no recursion. A network that answers every DNS query with a resolver of its own refuses those queries, and
no certificate was issued ("NS … returned REFUSED", the fresh install of 2026-12-03). With the option, the host needs
the recursive resolvers only; Let's Encrypt still reads the record from Cloudflare over the internet. Skipping the
look-up alone made Traefik ask Let's Encrypt 2 s after the record was made ("NXDOMAIN"), hence the 60 s wait.

**Diagrams updated:** none (no element of C1 to C3 moves; the sentence on the Compose install in `c2-containers.md`
stays true).
