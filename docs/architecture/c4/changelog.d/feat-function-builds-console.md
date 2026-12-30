## 2026-12-30: Customer console for GitHub Builds

**What changed:** The Functions page reads project grants and the function build API, including archived attempts, verified digests and linked deployments. It sends source selections and manual requests to the project API; the browser never contacts the worker or registry to build or roll back.

**Why:** Customers need to distinguish a requested build from the deployment that is actually serving. A repository connection does not by itself authorize builds.

**Diagrams updated:** none. The customer console uses the existing project API and function build worker described in `c3-components.md`.
