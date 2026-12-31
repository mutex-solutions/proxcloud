## 2026-12-31: Runner standby windows

**What changed**
- The runner store writes one `RUNNER_STANDBY` cloud row for each window in which a pool stands ready, with the idle target and size of that time. It opens and archives the row in the transaction that activates, drains or reserves for the pool. `RUNNER_POOL` stays the quota row.
- `billingresource` rates these rows as `runner_standby`, and the default plan prices them and the `runner` job totals.

**Why:** the charge already bills live and archived rows from creation to archive, so standby needs no interval logic of its own. A shortage of five minutes ends a window at its start, so a short one does not split an hour into two charged ones.
