## 2026-12-30: Metal delivery and return checkpoints

The operator controller coordinates a managed node's delivery and return through the existing exclusive lease and read-only Ironic gateway. A durable per-lease phase fences legacy writers; assignment checks bracket the API read. Receipts, phase and final IPAM release share the lease transaction. An authorized return works without an engine read. Hardware mutation, billing and stock reuse remain outside the boundary.
