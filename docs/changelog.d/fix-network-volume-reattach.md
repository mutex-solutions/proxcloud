### Fixed

- Reattaching a public network after a rollback or restore could remove the reverse DNS name (PTR) of an address the server still held. The server now keeps that name.
- A disabled Proxmox location could refuse to reattach a volume to a server with snapshots. You can now reattach it if the disk quota has room for the volume in each snapshot.
