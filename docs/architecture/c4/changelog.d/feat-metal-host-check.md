## 2026-12-31: Check new Proxmox servers

**What changed:** A durable Metal job checks the chassis, management MAC and disk serials of a new Proxmox server through the install engine. It checks all registered Proxmox providers and claims the disks against the Metal inventory before recording a successful check. The engine package adds an inspect interface that starts only a server that is off and sends no power-off or reset before the inspection agent has answered.

**Boundary:** The check does not erase or install anything, is not evidence that a disk is empty, and does not expose the server to rental or placement.
