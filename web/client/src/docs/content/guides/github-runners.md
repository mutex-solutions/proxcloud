# GitHub runner pools

Open **Platform → GitHub runners** in the project that will reserve the VM capacity. Even viewing pools requires permission to manage that project’s cloud resources. If the entry is missing, check the selected project and compute location with your project manager or operator. Access to another project, or a GitHub connection for Builds, does not grant runner access here.

## Connect and check quota

1. A GitHub organization administrator authorizes the **runners** App for this project. Enter the organization login, not a password, token or private key. Check **Connected** before continuing. Connecting again replaces this project’s organization; it does not activate a pool.
2. In **Check capacity**, enter the exact name of a runner group restricted to private repositories and a pool name. Only allow trusted workflows: jobs have root inside the guest. Public groups are refused, and fork approval settings are not checked by the platform.
3. Choose a size, maximum number of VMs, idle target and longest job. **Preview quota** shows the project reservation for the maximum: VM slots, vCPUs, RAM and disk. It does not check GitHub policy, guarantee node capacity, reserve anything or start a VM. If the result is preview-only, ask the operator about site admission.
4. **Reserve paused pool** asks the server to check admission, including the private group, and reserve quota. A successful new pool is **PAUSED**. Use the `runs-on` line returned for that pool in the trusted repository’s workflow, and keep `timeout-minutes` within the configured longest job. A label alone is not evidence of an online runner.

An idle target of zero keeps no warm standby. The next assigned job may wait for a VM to start. A positive idle target is not guaranteed capacity: starting, idle, busy and removing machines all occupy slots. A full pool need not have a spare. **Assigned and waiting** counts assignments known to the pool, not every job still queued at GitHub.

## Resume, drain and remove

- **Request resume** submits an intent. While resume is pending the state may still be **PAUSED**. Wait for the server to report **ACTIVE**; even then it does not mean a job has started. Use **View slots and jobs** to inspect recorded VM slots and recent job records.
- **Drain pool** stops new reservations. A **DRAINING** pool keeps existing slots until removal is confirmed. Wait for **PAUSED**. **BLOCKED** means admission is blocked; check the project connection and ask your operator about the site. Do not change workflow labels to work around it.
- **Delete pool** is available on paused pools with no pending operation. An accepted deletion can remain pending. The quota is released only after confirmed cleanup, not when you click the button. Refresh the list after an error or an interrupted request before trying again.

If policy or billing changes, the pool drains automatically and shows why. After fixing the cause, wait for **PAUSED** and request resume. If GitHub confirmed the App installation was suspended or removed twice, idle VMs may have been removed without deregistration; check GitHub for leftover registrations. Three consecutive boot timeouts put new reservations on a delay until a runner boots successfully. Surplus spares are retired after five minutes only if a fresh GitHub demand check still shows excess capacity.

The pool list refreshes while open. Refresh expanded slot and job records separately. Missing evidence is not proof that a job ran, did not run, or incurred a charge. Reported minutes are not an invoice.
