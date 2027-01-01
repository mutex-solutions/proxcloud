## 2026-12-31: Existing servers follow their flavor's network speed

The provider sync ends each enabled project with a pass over the servers whose cards differ from their flavor. It uses the inventory the sync has just proved, takes the admission lock that customer actions and migrations use, and stores nothing: a pass that was cut off goes on with the next sync. The per-minute sampler only reads. There is no new job, queue or collection.
