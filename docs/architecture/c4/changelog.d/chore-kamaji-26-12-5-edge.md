## 2026-12-28: Kamaji 26.12.5-edge

**What changed:** the platform upgrades the Kamaji CRDs in place before rolling the controller. From 26.12.4-edge,
no tenant API server or konnectivity agent is replaced.

**Why:** the new controller leaves the managed tenant pod templates unchanged. The plan distinguishes this from
upgrades from 26.11.2-edge, which also roll the agents.

**Diagrams updated:** none; the component boundaries are unchanged.
