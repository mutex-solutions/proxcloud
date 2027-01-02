## 2026-12-31: An interrupted provisioning or deletion of a project is finished

**What changed:** `provisionAll` stores an entry in `project.provisionFailures` for every provider it is about to provision, before the first provider call, and writes the map again after each one. The existing retry finishes what a process that died left. `TeardownProject` starts only when the lock `project-attach:<id>` is free. `teardownGone` adds the object stores and Proxmox providers that only `provisionFailures` names (`unfinishedServices`), so their legs remove a store user, or a pool and security group, that has no binding. `dropProjectRows` returns its errors and runs before the project is `DELETED`. `teardownSandboxes` retries when a provider cannot be read. The purge of a Ceph user that RGW does not know is done.

**Why:** A binding is stored after the provider's objects are made, failures were stored after the last provider, and nothing looks at a project again once it is `DELETED`. A crash or one failed query in between left a project without providers, or records and provider objects without a project.

**Diagrams updated:** none. No new component, route, table or grant.
