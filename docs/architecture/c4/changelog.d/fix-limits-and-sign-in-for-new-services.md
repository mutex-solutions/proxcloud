## 2026-12-26: registry tokens under the SSO guard, and shares of the DNS work

**What changed**
- The registry's token service asks the guard of organization SSO about the member of a token
  (`sso.Service.GuardToken`). `registry_tokens` of a person are deleted with his `client_api_keys`, in the transaction
  that turns enforcement on.
- The DNS names engine has places for two groups, zones on PowerDNS servers and what is in the internet, and the last
  free place of each is for a project that has none. A proof in the site's zone counts for its project, and work that
  calls servers of both groups has three places. Up to eight lock connections per replica, before four.
- A proof locks its owner and the zone of its own name, no longer every zone in which its certificate has a value.
- The engine's sweep is two maintenance jobs, `dnsNames` and `dnsNamesPowerDNS`, each with a lock and 500 names of its own.
- `POST /project/{id}/dns-lookup` calls the public resolvers only, no longer those of the DNS provider.
- The provider's connection test calls its resolvers, TCP port 53.
- `dns_lookup` has a second count per project, for checks of certificate names.

**Why**
- A registry token acts as its member, so what ends his API tokens has to end it.
- One project with many changes, or one server that hangs, kept the others from their zones.
- A resolver of the operator's network answers with names and addresses that no customer should read.

**Diagrams updated:** c3-components.md (rows "DNS names" and "Container registry, token service")
