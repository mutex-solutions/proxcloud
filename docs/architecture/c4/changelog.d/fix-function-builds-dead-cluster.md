## 2026-12-31: Function builds are independent per location

**What changed:** The function build worker counts its limit of one open attempt per location instead of over all of them. An attempt whose cluster cannot be read is closed as lost after the build time limit plus five minutes, and its cleanup is given up after a day. The executor switch holds back starts only; the site switch and the project list still stop running attempts. A Remove confirmed for a cluster that does not answer does not wait for build attempts.

**Why:** One cluster that stopped answering held the only slot of the installation, the deletion of its project and the Remove of its site for ever.

**Diagrams updated:** none. This is the behaviour of the existing function build worker.
