### Fixed

- The installer and Proxmox provider saves reject malformed network isolation lists instead of treating a single string as an empty list. Platform setup reports existing errors, and the operator can correct a single address or range in the provider form.
- The installer records SSH keys on first contact and refuses changes on repeat connections. A new management or object-store VM can reuse its predecessor's address. The installer passes the Proxmox CSI token directly to `kubectl` without a temporary file.
- Vault chart 0.5.2 limits each source address to 64 of the public endpoint's 256 connections. Clients behind the same NAT share the limit.
- Desktop builds use fixed noVNC, websockify and NumPy versions. Interpreter builds use a repository-specific signing key for Node.js 22. Image builds pin the Dockerfile frontend by digest, and Helm checks verify the hashes of their Python dependencies.
- Release issue updates now use the maintainer list rather than repository membership to recognize post-merge edits and manual release comments.
