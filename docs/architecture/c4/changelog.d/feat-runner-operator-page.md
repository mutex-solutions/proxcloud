## 2026-12-31: Operator page for GitHub runner sites

**What changed**
- The admin console gets a runners page over the existing admin routes: fleet, site preparation and site draft. The GitHub App registration for all three purposes is one form on the integrations page, which the runners page reuses.
- The fleet route adds the boot failures and the drain reason of a pool.

**Why**
- An operator could only take these steps with API calls and had no place that names the next one. Admission stays where it was: the page produces proposals, and the approvals file decides.
