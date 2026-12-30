### Fixed

- When two requests delete the same Proxmox server snapshot, the second no longer returns `502` if a fresh list
  confirms the snapshot is gone. It returns `404`, or `409` if Proxmox reports that a snapshot deletion is still
  running. A failed read is not treated as proof of deletion (refs #721, #677).
