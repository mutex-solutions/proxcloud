### Fixed

- GitHub runner pools now use the opening session's job counts for cold starts and keep advancing VMs while queue polling is quiet. Late job events are accepted for the same runner after guest shutdown, without reopening the VM or reversing a confirmed site loss.
