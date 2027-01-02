## 2026-12-31: Mail server app

The optional mail bundle runs Mailu and Proxmox Mail Gateway on separate project VMs. Guests download the software at installation. The gateway filters inbound SMTP and queues direct deliveries; the mailbox VM holds the signing key and can use an authenticated relay instead. Portal notifications still use the site's SMTP configuration.
