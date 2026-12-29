## 2026-12-29: HAProxy 3.2.31 in the services gateway chart

**What changed**
- Chart `proxcloud-services-gateway` 0.5.2 runs HAProxy 3.2.31. Its configuration is that of 0.5.1.

**Why**
- HAProxy 3.2.29 ends itself when a client under the bandwidth limit stops reading a chunked answer, and with it every connection of that pod.

**Diagrams updated:** none. The connections stay the same. Updated the chart's row in `c2-containers.md`.
