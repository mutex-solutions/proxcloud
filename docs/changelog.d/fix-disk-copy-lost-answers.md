### Fixed

- A short outage of a Proxmox node or its API no longer fails a server that is being created from disk files, or an operator's disk copy. The job waits, shows the reason under **System > Migration** and goes on with the next answer. A customer's import still ends 20 hours after its creation.
- A disk copy whose answer was lost no longer keeps its storage closed to all other imports for ever. After five minutes the portal checks the tasks, the VM and the storage. It repeats a request that never ran, and lets **Cancel** remove a disk that was copied. If it cannot prove the outcome, it removes nothing and names what to check.
- Copies that an earlier version left without a result are checked at the start of the API and then every hour. Once their task has ended, their storage is free for other imports, and a customer's failed import also releases its quota. The API logs a warning for a migration that needs attention and for each copy that still blocks its storage.
