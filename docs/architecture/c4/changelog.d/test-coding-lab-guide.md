## 2026-12-31: Show coding tasks on the C4 pages

**What changed:** The context has GitHub.com and the model vendors as external systems. The container page says that each turn of a coding task runs in a sandbox of its own and that the API pods have workers for it. The component page has the API and store, and the worker and runner. The built-in template `dsh` joins the images that the template workflow builds.

**Why:** The parts of the feature came one by one and changed no diagram. Together they add two outside systems: the customer's sandbox reaches the vendor with the customer's key, and only the portal writes to GitHub.

**Diagrams updated:** C1 system context.
