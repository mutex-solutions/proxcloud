## 2026-12-31: Let the runner pools of one organization poll side by side

**What changed:** The runner controller no longer runs one pass at a time per App installation. Pools of an installation share only its rate-limit hold. Quiet pools use at most three of the four workers of a replica and take shorter polls when there are more of them; the last worker is for pools with a VM on its way in or out. A VM step reads the private runner group on GitHub once and repeats only the checks in the database, at the site and on Proxmox. The registration still reads the group again.

**Why:** GitHub holds an empty poll for about 50 seconds, and all pools of an installation share one hourly request limit. The number of workers stays at four because every poll holds one of the process's eight PostgreSQL lock connections.

**Diagrams updated:** none.
