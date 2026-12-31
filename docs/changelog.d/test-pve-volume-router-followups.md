### Fixed

- Added router regression cases for attaching a volume to a VMID that is still building, retyping a volume on an
  unfinished server, and creating a volume whose provider disk ID is still held by another project. The cases
  check the retry response and that neither the foreign row nor its ownership changes (refs #721, #694, #697).
