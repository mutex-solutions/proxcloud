# C3/C4: One-job GitHub runner registration

| Component | Responsibility | Status |
|---|---|---|
| `project.Handler.SDKRunnerRegistrar` | Resolve the project's current runners-purpose App grant and site qualification, pin the selected set, and recheck the durable VM intent. | Implemented, not an activation switch |
| `runners.NewSDKRegistrar` | Call the pinned Actions scale-set SDK for JIT, identity reads and deregistration. | Implemented against fakes |
| `githubapp.Client.PrivateRunnerStatus` | Check installation owner, private group and exact runner detail using the existing scoped read grant. | Implemented; scale-set visibility requires S1 |

```mermaid
sequenceDiagram
  participant VM as VM runtime under slot lease
  participant A as SDK registrar
  participant DB as Project and runner ledger
  participant GH as GitHub (qualification pending)
  VM->>DB: Commit mint intent
  VM->>A: Mint for the prepared slot
  A->>DB: Check revision, site, pool, VM and lease identity
  A->>GH: Verify private group, selected scale set and unused name
  A->>DB: Recheck intent and admission
  A->>GH: GenerateJitRunnerConfig once
  A->>DB: Recheck before returning
  A->>VM: Matching ID, name and memory-only configuration
  VM->>A: Observe or remove after durable remove intent
  A->>GH: Recheck grant, set, name, immutable ID and organization detail
  A->>DB: Recheck exact slot and grant
  alt Known non-busy runner and authorized removal
    A->>GH: RemoveRunner once
    VM->>A: Require fresh absence evidence before releasing the slot
  else Busy, uncertain or stale
    A->>VM: Hold the registration
  end
```

The scale-set SDK v0.5.0 exposes an identity, not online/busy state. The
[organization runner detail endpoint](https://docs.github.com/en/rest/actions/self-hosted-runners#get-a-self-hosted-runner-for-an-organization)
documents these fields for self-hosted runners. **S1 still needs to prove** that
scale-set registrations appear with the same IDs and names, that busy removal
is refused, and that a deleted ID gives the runner-specific not-found response.
Without those observations the site must not qualify execution. Aggregate
counts, a bare 404, a name collision or an unconfirmed write are not proof.

The registrar never persists or logs the JIT configuration. The runtime owns
durable one-shot intents and the guest handoff. Reconciliation after a lost
response must not repeat the effect or adopt an unrecorded identity by name.
