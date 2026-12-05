## 2026-12-05: the E2B compatibility suite checks outbound allow lists (#565, tests and docs, no new element)

**What changed:** no component, container, route or relation, and no product code.

- `test/e2b-compat/compat.py` gains `egress_allow_lists`: three sandboxes in allow-list mode (by address, by domain,
  by wildcard), each blocked target with a control in the suite's open sandbox. The file now runs `main()` only as a
  script, so `test/e2b-compat/test_egress_checks.py` can load it and run the checks against a model of the policy: a
  self-test of the checker, which reads no product code. The `installer` job of `test.yml` runs it.
- `docs/e2b-compat.md`: the limits of a domain in `allowOut` (item 9 of "What does not work"), and what the new
  checks need from a location.

**Why:** plan v0.14.0, FW9. The relation "sandbox pod to the internet, filtered by its own Cilium policy" promised
allow lists by domain that the suite did not check, and the guide's one sentence on them was wider than what a domain
rule does: it allows addresses, one label deep, only after a lookup through the cluster DNS (any such lookup on the
sandbox's machine), and DNS itself stays open for every name.

**Diagrams updated:** none; no element of C1 to C3 moves.
