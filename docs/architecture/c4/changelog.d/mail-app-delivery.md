## 2026-12-31: Mail gateway firewall decisions

The app runner records both public addresses before showing DNS tasks, rechecks current mail destinations before publication and checkpoints all roles' firewall openings before DNS. The mail hook binds outbound SMTP approval to a gateway UUID. A conditional acknowledgement leaves interrupted or superseded decisions pending for the next runner pass. App detail caches the gateway's reverse lookup for one minute.
