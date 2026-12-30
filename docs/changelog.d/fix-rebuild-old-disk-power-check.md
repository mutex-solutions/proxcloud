### Fixed

- A Proxmox rebuild rechecks the server just before deleting the old boot disk. If the server has stopped, is paused or locked, or its status cannot be verified, the worker keeps the old disk until it confirms the server is running on the replacement.
