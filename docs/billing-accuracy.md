# Billing accuracy: what gets counted

ProxCloud records resource state, rates it against the operator's price plan, and places the charges
on a billing profile's bill. A project can use its own profile or the organization's profile. This
guide covers native billing; check the [resource types and rates](billing.md#resource-types--billable-attributes)
and [billing provider settings](billing.md#which-engine-charges-native-vs-external) before going live.

## What idle and failed mean

| Resource | What the native meter counts |
|---|---|
| VM, disk, public IP | A new VM is billed from its recorded creation time, not the `202 Accepted` response. A queued build or one rolled back without a VM costs nothing. A stopped VM is billable; a retained disk or public IP can also be priced independently. |
| Function | No compute charge at zero instances. A configured minimum can keep instances running and billable even without requests. A start that never becomes ready is not billed; an interval that does serve can accrue from the start, including startup time. The native engine bills running intervals in minutes, taking the observed instance count into account. |
| Sandbox | Running compute is priced by the minute from the recorded ready time, rounded up to whole minutes with a minimum of one. A pending row without a billable start does not accrue. Older rows can use an estimated start if the sandbox vanishes between observations. A retained snapshot is a separate storage item where the release supports it. |

A failed request is not a universal signal to zero a bill: a resource may already have been reserved
or started. For service-specific rules, see [function billing](billing.md#functions),
[failed function starts](managed-functions.md#a-start-that-never-serves), and
[sandbox billing](managed-sandbox.md#32-billing).

## If the cluster or billing jobs are unavailable

- **Cluster observation is periodic, not a per-request usage ledger.** With the scheduler enabled,
  jobs sample Proxmox resources and read sandbox and function state. Separate reconciliation jobs
  refresh inventory and align function records with Deployments. See [job catalog](jobs-scheduling.md#job-catalog).
- **Meter freshness has a cutoff.** For a previously observed Proxmox provider, or a function provider
  whose Deployment sync has reported a successful read, native billing can continue using last-known
  state during a short outage. Once the heartbeat is stale (30 minutes), the charge job skips
  accrual for the affected resources and advances the usage watermark. Time written off is not
  back-billed on recovery. This is not a universal cutoff for every meter: sandbox usage has its own
  sync, and a never-observed provider has no heartbeat to age out.
  See [Metering staleness](billing.md#metering-staleness).
- **A charge job failure and a meter outage are different.** Durable native jobs keep the original
  billing cutoff. A bill waits to be issued while charge work for that cycle is pending, running or
  failed after retries. There is no historical reconstruction from an exact snapshot of all prices and
  inventory, and an issued invoice is not rewritten by a late charge. Missing intervals after issuance
  require operator reconciliation. See [Durable jobs](durable-jobs.md) and
  [Finalizing bills](billing.md#finalizing-bills-send).

## Check before charging customers

1. Confirm the active price plan and billing profile, and test that scheduled metering and billing run.
2. Compare a sample bill's resource IDs, dates, sizes and rates against the cluster inventory and the
   project's usage history. Include an idle resource, a failed start and a successful stop.
3. Inspect meter freshness, provider sync and charge-job status when the figures differ. Resolve the
   discrepancy before treating the preview as a verified invoice. For a released deployment, check the
   [evidence and limitations for its tag](https://github.com/mutex-solutions/proxcloud/releases).
