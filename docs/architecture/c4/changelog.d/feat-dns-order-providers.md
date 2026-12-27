## 2026-12-27: Certificate proofs use the DNS provider's rules

**What changed**
- If only Cloudflare tokens cover a name, the names engine still writes in a working connected zone.
  Token orders keep the token id and look up the zone again at write time.
- If another provider covers the name, the portal compares the closest public delegation with each
  candidate, including the connected zone. Only one match allows a probe or proof in that zone.
  A tie, a mismatch or an unknown delegation gives a DNS or CNAME task instead.
- The names engine and Cloudflare-only tokens keep the 90-second deadline from the last write.
  Other token proofs use their provider's wait and poll interval. At least one resolver must answer
  and every answer must show the proof for it to count as visible.
- Cleanup tries the writer first in the recorded provider and zone. A failed Cloudflare lookup allows
  another token for that zone to try. A lost delete reply does not. Older orders with just a token id
  keep the fallback search.
- Both kinds of TXT set changes use a lock and a durable marker. Guarded writes retry confirmed conflicts only.
  Unguarded writes require a readback. A lost reply keeps the marker until five minutes after the last possible
  send. Orders keep pending changes in the journal without counting the wait as a cleanup attempt.

**Why**
- A stored active zone does not prove a delegation. Different providers can share a zone id,
  and a late write can otherwise put a proof back after cleanup or overwrite another value at the same name.

**Diagrams updated:** c3-components.md (DNS tokens, certificate orders and renewal)
