### Added

- **Compose: an install option for a network that answers DNS itself** (#647, `deploy/compose/compose.yaml`,
  `deploy/compose/proxcloud-up.sh`, `deploy/compose/README.md`). Before Let's Encrypt validates, TLS mode
  `acme-dns-cloudflare` looks the challenge record up at the zone's authoritative name servers, with queries that ask
  for no recursion. On a network that sends every DNS query to a resolver of its own, which refuses such queries, no
  certificate was issued ("authoritative nameservers: NS … returned REFUSED") and the portal served Traefik's own
  certificate. `./proxcloud-up.sh install --acme-dns-disable-ans-checks` writes `ACME_DNS_DISABLE_ANS_CHECKS=true` to
  `.env`, and Traefik runs with `--certificatesresolvers.le.acme.dnschallenge.propagation.disableanschecks=true`
  (Traefik v3.7), and `ACME_DNS_DELAY_BEFORE_CHECKS=60s` with `propagation.delaybeforechecks`: without the look-up
  Traefik asked Let's Encrypt at once, 2 s after the record was made, and every name failed with "NXDOMAIN looking up
  TXT"; with the 60 s wait all four certificates were issued. A later `install` without the flag and every `upgrade`
  keep it; `--no-acme-dns-disable-ans-checks` turns the look-up on again (and the wait back to `0s`). Off by default:
  an install without the flag runs as before. The README lists the zone's name servers among the outbound needs of
  the mode and describes the symptom, the cause and the setting. *Test.* `deploy/tests/test_compose_production.py`:
  the rendered Traefik command has the flag `false` and the wait `0s` by default and `true` and `60s` with the option,
  kept by a re-run and an upgrade; the option is refused outside `acme-dns-cloudflare` and outside `install`.
