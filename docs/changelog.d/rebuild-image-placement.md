### Fixed

Proxmox rebuilds now reject images that cannot be cloned to the server's node before changing the server. The console explains when to create a new server from the image instead, and failed rebuilds report what went wrong without exposing provider errors.
