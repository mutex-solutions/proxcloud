# GitHub runner pools

Open **Platform → GitHub runners** in the project that will reserve the VM capacity. Even viewing pools requires permission to manage that project’s cloud resources. If the entry is missing, check the selected project and compute location with your project manager or operator. Access to another project, or a GitHub connection for Builds, does not grant runner access here.

## Connect and check quota

1. A GitHub organization administrator authorizes the **runners** App for this project. Enter the organization login, not a password, token or private key. Check **Connected** before continuing. Connecting again replaces this project’s organization; it does not activate a pool. Pools of the same App installation continue under the new connection. After the App was uninstalled and installed anew, old pools cannot resume: drain and delete them, then create new ones.
2. In **Check capacity**, enter the exact name of a runner group restricted to private repositories and a pool name. Only allow trusted workflows: jobs have root inside the guest. Public groups are refused, and fork approval settings are not checked by the platform.
3. Choose a size, maximum number of VMs, idle target and longest job (at most 24 hours). **Preview quota** shows the project reservation for the maximum: VM slots, vCPUs, RAM and disk. It does not check GitHub policy, guarantee node capacity, reserve anything or start a VM. If the result is preview-only, ask the operator about site admission.
4. Leave **Network** on **Isolated runner network** unless the jobs must reach servers of this project. With a project network, everybody who can start a workflow in these repositories, pull requests from forks included if your GitHub settings let them run, can reach those servers. On a network with DHCP the jobs can also use their addresses. The network cannot be deleted while a pool uses it. The form lists only the networks that your operator offers for runners; without a **Network** field there are none, and the pool is isolated.
5. **Reserve paused pool** asks the server to check admission, including the private group, and reserve quota. A successful new pool is **PAUSED**. Use the `runs-on` line returned for that pool in the trusted repository’s workflow, and keep `timeout-minutes` within the configured longest job. A label alone is not evidence of an online runner.

An idle target of zero keeps no warm standby. The next assigned job may wait for a VM to start. A positive idle target is not guaranteed capacity: starting, idle, busy and removing machines all occupy slots. A full pool need not have a spare. **Assigned and waiting** counts assignments known to the pool, not every job still queued at GitHub.

### What the longest job does

GitHub does not know this limit. Set `timeout-minutes` in the workflow at or below it. The job then has 30 more minutes for its `always()` steps. A job that still runs after those 30 minutes is cut off: the run fails at GitHub and its `always()` steps do not run. In rare cases a VM that waited for hours takes a job late and stops it earlier. That job is recorded as lost and is not billed; run it again.

## What a pool costs

- **Standby.** While the pool is **ACTIVE**, the idle target costs as much as that many servers of the pool's size, also while its machines start or run jobs. An idle target of zero has no standby cost. Hours are counted as for a server: each one that was started.
- **Job minutes.** A finished job with verified times adds its vCPU-minutes and GiB-minutes once. A lost job, or one without verified times, costs nothing.

Standby stops when the pool drains, after three failed starts in a row, and when the site has had no room for any machine of the pool for five minutes. The maximum of the pool is reserved quota and costs nothing. Runner machines are not listed as servers or volumes on your bill. Your operator sets the prices.

## Resume, resize, drain and remove

- **Request resume** submits an intent. While resume is pending the state may still be **PAUSED**. Wait for the server to report **ACTIVE**; even then it does not mean a job has started. Use **View slots and jobs** to inspect recorded VM slots and recent job records.
- **Drain pool** stops new reservations. A **DRAINING** pool keeps existing slots until removal is confirmed. Wait for **PAUSED**. **BLOCKED** means admission is blocked; check the project connection and ask your operator about the site. Do not change workflow labels to work around it.
- **Resize pool** is available on paused pools with no pending operation. Drain an active pool first and wait for **PAUSED**. You can change the size, the maximum, the idle target and the longest job. The project quota changes at once by the difference. The pool keeps its workflow label and its network and stays paused until you request a resume.
- **Delete pool** is available on paused pools with no pending operation. An accepted deletion can remain pending. The quota is released only after confirmed cleanup, not when you click the button. Refresh the list after an error or an interrupted request before trying again. If the runners App was uninstalled, its scale set stays in the runner group at GitHub under the pool’s name. Your organization administrator can remove it there.

If the organization is no longer connected, for example because the person who connected it left the project, the pools stay in the list and still hold their quota. You can drain and delete them. To create, resize or resume a pool, connect the organization again.

If policy or billing changes, the pool drains automatically and shows why. After fixing the cause, wait for **PAUSED** and request resume. If GitHub confirmed the App installation was suspended or removed twice, idle VMs may have been removed without deregistration; check GitHub for leftover registrations. Three consecutive boot timeouts put new reservations on a delay until a runner boots successfully. Surplus spares are retired after five minutes only if a fresh GitHub demand check still shows excess capacity.

The pool list refreshes while open. Refresh expanded slot and job records separately. Missing evidence is not proof that a job ran, did not run, or incurred a charge. Reported minutes are not an invoice.
