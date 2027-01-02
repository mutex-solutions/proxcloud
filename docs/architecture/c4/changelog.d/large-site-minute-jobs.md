## 2026-12-31: Minute jobs and lists of a large site

**What changed:** `SweepPeerings` looks at a connected peering without the `sdn-apply` lock, over the vnets, zones and nodes read once per location (`Client.PeerSnapshot`). When the path or the rule differs it takes the lock and reads the row and the live state again before it ends or repairs anything. When only the health is another one it takes the lock just to save that. Each pass goes through the rows in another order. `pgdoc.BuildIndexes` also builds indexes on `cloudResourceHistory` and, as the first table with columns of its own (`Index.Columns`), on `durable_job`. `pvePublicIp` gets an index with the start. The state sampler reads the wanted network speeds once in a pass (`WithPassReads`). Lists of reverse names read the zones, addresses, projects and names of a request once.

**Why:** With some hundred connected peerings the sweep held the lock for most of each minute and refused other network changes. The other reads grew with the number of projects, addresses or archived rows.

**Diagrams updated:** none.
