## 2026-12-31: Restore three Vault voters

**What changed:** A recovery case of a three-voter Vault stops every StatefulSet, makes three claims in one data slot and restores into the chart stage `seed`. The new recovery phase `joining_voters` runs the stages `join-one` and `complete` with `vaultInstall.joinNext`, which the first setup uses too. `vaultRecovery.Target` holds the voters that have joined. The installation's workload changes in one commit, when all three are healthy. A replaced case keeps all three of its claims in `RetainedDisks`. The workload edge is rendered again with the third voter.

**Why:** A restore was refused for three voters. A Raft snapshot goes into one voter; peers that start with old disks could bring back an old state, so they always start empty and only after the restore.

**Diagrams updated:** none. Updated the code view.
