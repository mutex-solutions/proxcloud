## 2026-12-31: Gateway log publisher

**What changed:** Operators can publish one trusted broker partition per S3 provider into a private collector spool. The immutable archive holds the original observations and the cursor for atomic publication and restart. The operator runs the publisher independently of the gateway and portal.

**Why:** Pod replacements and publisher restarts must not reset a source sequence or silently skip a missing broker offset. The gateway archive is still not independent proof of usage, and a gap before the broker is still a coverage failure.
