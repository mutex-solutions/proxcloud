## 2026-12-31: Recover interrupted ISO operations

**What changed:** The API revisits ISO operations at startup and on a timer. URL downloads record the staging volume and inode and keep the file locked. The API takes the media row lock only for the provider push, leaving database sessions free during downloads. Recovery takes the provider upload lock without opening admission. A manager can resolve a lost task ID only after complete task and file reads; the audit event commits with the new state.

**Why:** A request can end after Proxmox accepts the copy or before local cleanup. The storage node need not be the API node running the copy. Neither elapsed time nor the loss of a staging mount proves that space is free.

**Diagrams updated:** C3 Proxmox provider components table.
