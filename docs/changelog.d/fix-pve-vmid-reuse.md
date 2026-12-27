### Fixed

- Retry Proxmox image builds, image imports and detached volume holders when another VM takes the chosen ID. Wait before resuming a locked server build. A rejected start-up CD upload no longer blocks VM ID reuse. Sync can clear an interrupted upload once the upload task has stopped and the original VM is gone.
