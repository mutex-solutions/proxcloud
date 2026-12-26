## 2026-12-27: Peer fence proposals

**What changed**
- Test connection and the provider and installation pages compare the saved peer list with a proposal. The proposal includes named installation APIs and excludes known public ingress, including the sandbox entry that stage 60 registers.
- Only a separate provider request can replace or remove `network.peerBlockedCidrs`. A changed proposal returns a conflict and the new list. The firewall sync reads the confirmed list alongside local rules.

**Why**
- Saved settings cannot prove which public addresses still serve customers. The operator checks the list before changing tenant access at each location.

**Diagrams updated:** none; `c4-code.md` (managed firewall rules).
