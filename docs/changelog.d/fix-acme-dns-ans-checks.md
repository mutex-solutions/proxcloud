### Added

- **Compose: an install option for a network that answers DNS itself** (#647, `deploy/compose/compose.yaml`,
  `deploy/compose/proxcloud-up.sh`, `deploy/compose/README.md`). Before Let's Encrypt validates, TLS mode
  `acme-dns-cloudflare` looks the challenge record up at the zone's authoritative name servers, with queries that ask
  for no recursion. On a network that sends every DNS query to a resolver of its own, which refuses such queries, no
  certificate was issued ("authoritative nameservers: NS … returned REFUSED") and the portal served Traefik's own
  certificate. `./proxcloud-up.sh install --acme-dns-disable-ans-checks` writes `ACME_DNS_DISABLE_ANS_CHECKS=true` to
  `.env`, and Traefik runs with `--certificatesresolvers.le.acme.dnschallenge.propagation.disableanschecks=true`
  (Traefik v3.7). A later `install` without the flag and every `upgrade` keep it; `--no-acme-dns-disable-ans-checks`
  turns the look-up on again. Off by default: an install without the flag runs as before. The README lists the zone's
  name servers among the outbound needs of the mode and describes the symptom, the cause and the setting. *Test.*
  `deploy/tests/test_compose_production.py`: the rendered Traefik command has the flag `false` by default and `true`
  with the option, kept by a re-run and an upgrade; the option is refused outside `acme-dns-cloudflare` and outside
  `install`.
