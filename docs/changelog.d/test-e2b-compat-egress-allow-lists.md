### Added

- **The E2B compatibility suite checks outbound allow lists, and the guide says what a domain rule does**
  (`test/e2b-compat/compat.py`, `docs/e2b-compat.md`). Until now the suite ran one outbound rule end to end, "no
  internet"; an allow list was only ever checked as a rendered policy. Three checks more, each in a sandbox of its
  own in allow-list mode:
  - by address: the listed address opens, another one stays blocked;
  - by domain: the listed name opens; an address nobody looked up, a name that is not listed and port 443 of the
    rule's resolver stay blocked; a listed name that resolves to a private address stays blocked;
  - by wildcard: `*.zone` opens a name one label deep, not the apex and not a name two labels deep.
  A target counts as blocked only when the suite's open sandbox reaches it, so a dead target fails the run. The
  checks have a test without a network (`test_egress_checks.py`: a model of the policy with one rule taken out at
  a time, and each check fails for its rule). The guide's item on network rules now lists the limits of a domain
  in `allowOut`: it allows the addresses a name resolved to, not the name; a wildcard is one label deep; only a
  lookup through the cluster DNS opens a name; IPv4 only; the resolvers are open on port 53 alone; and DNS answers
  for every name, so an allow list is not proof against data leaving through DNS. No product code changes. The
  checks run against a live location only; they have not run on one yet.
