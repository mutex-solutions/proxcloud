### Security

- **A restored server keeps the security groups it had.** An archive holds the firewall file of its time, which could put
  the server back into a group it had left or name a group that no longer exists. A node applies no firewall change while
  a VM on it names a missing group. The portal now sets the server's groups to those it had when the restore began, less
  any deleted since: while the restore runs, after it also when it failed, and before the server starts. A group rule keeps
  its settings, so one that is switched off stays off. If the groups cannot be set, the server stays stopped and the
  answer is `409`. Adding or removing a group of a server answers `409` while it is being restored
  (`internal/cloud/pve/backup.go`, `firewallsvc.go`).
- **A volume that a restore brought back dates from the backup, also when a later step of the restore fails.** Before, the
  same backup could then be refused for that volume (`internal/platform/project/backup_pve.go`).
- **The services sync takes references to deleted tenant groups out of project VMs.** Before, it only reported them. Groups
  and VMs the product did not make are still only reported (`internal/cloud/pve/firewall.go`, `internal/cloud/syncjob/job.go`).

### Upgrade notes

- **The first services sync after the update repairs what is there.** Each reference it takes out is one `WARN` log line
  with the VM and the group. No server restarts. The groups an earlier restore brought back and that still exist stay:
  check the security groups of servers that were restored. Do not restart the API while a server restore runs; if it
  happened, check that server's groups too.
  With the job scheduler off, start the sync with `POST /api/v1/admin/job/external-service/sync`.
