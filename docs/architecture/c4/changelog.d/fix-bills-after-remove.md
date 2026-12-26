## 2026-12-25: the bills end with what a Remove deleted

**What changed**

- Component "Platform runs": the write in which a Remove wipes its record, and the one that drops the records of switched-off object storage,
  end the customers' rows of the providers that the run took (the ids and connection revisions returned by `Runner.Disable`) and mark each provider with the time
  (`config.platformDataGoneAt`; `Runner.DataGone`, `admin.Handler.PlatformDataGone`). The next install takes the mark away.
- Components "Teardown", "syncjob" and "Container registry": a provider with the mark is not asked (`ExternalService.DataGoneSince`).
  Cleanup, registry metering, bucket sync and bucket creation check the mark and connection under the provider lock before writing billing rows.
  A bucket refresh updates only the row it read, never another bucket of the same name.
- Provider saves keep the current status and marks. They cannot reopen or repoint a store or registry during removal.
  A save keeps backup settings changed by a concurrent run and refuses a conflicting edit.
- A run takes only the providers that still have the connection stage register gave them (`Installation.GaveConnection`). Another one
  is the operator's from then on (`config.platformReplaced`, `platformlife.OwnsProvider`): no run disables it, ends its rows or adopts it.
  An address alone never identifies a store or registry. After an old Remove erased the keys, the operator can confirm the loss
  or keep the provider and its charges (`POST …/removed-provider/{serviceId}`). A sandbox provider is disabled
  on the first Remove, but not if the operator switched it on again after the seed credential was wiped.
- An approved apply can identify a store by its root key after an earlier switch-off dropped its records without ending the bills.

**Why**

- Nothing told an outage from the end of a store. The jobs keep the last size when a registry or a store does not answer,
  so projects went on paying for data that a Remove had deleted, and could not be deleted themselves. What a run deleted is known
  to the run alone, and only at its end.

**Diagrams updated:** none (docs/architecture/c4/c3-components.md, rows "Platform runs" and "Teardown")
