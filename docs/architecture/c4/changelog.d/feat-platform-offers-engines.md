## 2026-12-26: a managed-services platform sells the engines its settings name

**What changed**
- Component "Platform installations": `spec.databases.offer` beside `engines`. Stage `register` writes the entry of each engine in
  `engines` into the catalog of the databases provider when there is none, and its `closed` each time. The plan route reads that provider and the
  price rules for the row `databases.<engine>`, and the Check the price rules for the row `database-price`.
- An engine is on sale only while the BOM pins a database chart it is sold with (MariaDB: 0.7.0). The pin alone decides, so a BOM with
  the operator and an older chart stays valid.
- A save of a provider keeps the stored `closed` of an engine when it does not change it, because a run writes it too. On a platform's
  provider it also keeps the entry of an engine whose operator a run installed (`status.databaseEngines`) and the chart when it does not change it, and it is refused when it would sell an engine on a
  chart from before the one it is sold with.
- A Remove closes the engines whose operator goes with the cluster.

**Why**
- To install an operator and to sell its engine are two decisions: an upgrade must not start to sell anything, and an engine must be able
  to go off sale while its databases go on.

**Diagrams updated:** none; `c3-components.md` (row "Platform installations")
