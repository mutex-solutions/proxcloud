### Changed

- A server with an attached ISO can be moved and protected when the ISO is on a shared store and every host concerned is qualified to open it: the target of a move, the two hosts of a replicated server, or all hosts with shared disks. An ISO on a node-local store still has to be ejected first.
- UEFI and Windows 11 servers installed from an ISO can be moved and protected after eject. Their EFI and TPM disks are verified first and count as disks of the server.
