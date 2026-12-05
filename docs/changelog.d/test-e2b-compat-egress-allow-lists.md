### Added

- **The E2B compatibility suite checks outbound allow lists, and the guide says what a domain rule does**
  (#565; `test/e2b-compat/compat.py`, `docs/e2b-compat.md`; no product code). Until now the suite ran one outbound
  rule end to end, "no internet", and had no check of an allow list. Three checks more, each in a sandbox of its own
  in allow-list mode:
  - by address: the listed address opens, another one stays blocked;
  - by domain: the listed name opens; an address nobody looked up, a name that is not listed and port 443 of the
    rule's resolver stay blocked, while the resolver answers on port 53; a listed name that resolves to a private
    address stays blocked;
  - by wildcard: `*.zone` opens a name one label deep, not the apex and not a name two labels deep.

  A target counts as blocked only when the suite's open sandbox reaches it and the restricted sandbox resolves it,
  so a dead target or a name without an answer fails the run. The guide's item on network rules now lists the limits
  of a domain in `allowOut`: it allows the addresses a name resolved to, not the name; a wildcard is one label deep;
  only a lookup through the cluster DNS opens a name, and any such lookup on the sandbox's machine does (the known
  issue of 0.14.0); IPv4 only; the resolvers are open on port 53 alone; and DNS answers for every name, so an allow
  list is not proof against data leaving through DNS.

  *Test.* The checks run against a live location only. They passed on a lab when run from this pull request for
  0.14.0; the two lines added since (the resolver answers on port 53, a blocked name must resolve) have not run on
  one. `test_egress_checks.py` is a self-test of the checker, not of the product: it runs the checks against a model
  of the policy written in the test, with one rule taken out at a time, and each check fails for its rule. No change
  to the product can fail it. The policy the product renders is held by the Go tests `TestEgressPolicy`,
  `TestEgressPolicyGolden`, `TestNativeNetworkOnCreateAndReplace` and `TestNativeAndSDKCreateRenderTheSamePolicy`.
  The `installer` job of `test.yml` now runs the self-tests of `test/e2b-compat`, which no job ran before.
