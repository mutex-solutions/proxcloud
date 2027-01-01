## 2026-12-31: Install Proxmox VE on an approved server

The Metal job records the approved chassis, disk, inspection number and disk inventory together. It compares a second inspection and checks cluster membership before asking the install engine to insert the image. The existing ISO endpoint serves the site's image with the server's answer only during insertion, boot and installation. Its token identifies one machine and job generation, not a rental.

The job saves the installer start request before sending it and never repeats it. After two observations of the server powered off, it verifies that the drive is empty, starts the server from disk and deletes the engine record. The final checkpoint clears the BMC login and root password hash and marks the host installed. No customer network or billing record is involved.
