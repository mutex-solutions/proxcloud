### Fixed

- **The portal ends its idle connections to the platform's clusters after 90 seconds.** The job that looks for lost machines made a client
  every 15 seconds and left its connection open, so the first machine of a platform collected about 240 connections an hour until the
  API was restarted. In v0.17.1 and before only open pages and runs did this, a few connections at a time. The clients for Proxmox VE,
  TrueNAS and object stores have the same limit now. An open console is not affected.
