## 2026-12-27: Create a server from disk files

**What changed**
- A location can opt in to customer uploads and encrypted links. The API holds quota and returns a pending server while the migration worker checks the disks, repairs the guest and hands it over.

**Why**
- Customers can move a Linux server without access to the provider's storage. Keeping the VM in staging until repair succeeds keeps incomplete copies out of the project and off its bill.

**Diagrams updated:** `c4-code.md` describes the customer path. No new container.
