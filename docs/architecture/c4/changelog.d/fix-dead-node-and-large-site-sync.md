## 2026-12-31: Provider passes of the services sync run after a cut walk, and a dead node is not asked for firewall rules

`syncjob.RunWithResult` gives the walk over the projects 70 % of the time the run has left. The provider passes after it (`detectProxmoxCapabilities`) run with the rest. The providers of projects that the walk did not reach count as not proved for that run, so the seed sweep and the sandbox group sweep wait. The run still ends with an error.

The import store of a provider is listed once in a run (`pve.Service.ImportFiles`, kept in the run's context like the DNS zones), and each project filters that list (`RemoveOldImportFiles`). `RemoveImportFiles` is for the deletion of a project alone and reads the store itself.

`Service.vmsNaming` refuses on the first VM whose node Proxmox lists as offline, in any pool, before it reads a rule list. `Client.vmFirewallRules` asks a node no more once it did not answer.

**Diagrams updated:** none; no element moves.
