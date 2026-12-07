## 2026-12-07: the platform BOM pins sandbox chart 0.2.3 (#792, no new element)

**What changed:** no component, container, route or relation. `deploy/platform/platform-bom.yaml` pins
`proxcloud-sandbox` 0.2.3 by the digest its tag published
(`sha256:baf084e834e57cef42be99e26b92ba43acd3f3d9d2dfe12275bec60b1a5c15b5`), with `upgradeFrom` 0.1.0, 0.2.1 and
0.2.2. From this BOM a platform with placement `shared` holds the Role `proxcloud-sandbox-prepull` of #788: the
portal's identity `sandbox-system/proxcloud-sandbox` may list the pods of `sandbox-system`, and nothing else is added
to its reach.

**Why:** the fix of image adoption on a shared platform is in the chart, and a chart reaches a platform only through
the BOM that pins it. The move from 0.2.2 adds the Role and its binding and changes no other object; with placement
`separate` both versions render the same objects.

**Diagrams updated:** `c2-containers.md`: the chart label names 0.2.3, and the sandbox chart row says 0.2.3 is
published and pinned from 0.14.3.
