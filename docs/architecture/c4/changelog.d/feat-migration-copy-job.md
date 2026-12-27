## 2026-12-27: Copy import disks to a stopped VM

**What changed**
- Operators can start, inspect, cancel and retry a disk copy. The API worker saves each intent and task ID in `pveMigration`. It never boots the guest.
- The project holds a server and disk quota. Each store runs one copy at a time and keeps its free-space reserve. A copy that reached `ready` never expires.

**Why**
- A copy can outlive the API process. A missing reply must not start a second copy, and a reused VM number must not let cleanup delete another VM.

**Diagrams updated:** `c4-code.md` describes the worker and its record. No new container.

**Not verified:** a live Proxmox import.
