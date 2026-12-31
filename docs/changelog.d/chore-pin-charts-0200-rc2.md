### Changed

- The platform release moves to database chart 0.8.1 and Vault chart 0.5.1, and to the source helper that unpacks the archives GitHub sends, without which every function build from GitHub failed. Upgrade the platform to get them. An upgrade from 0.20.0-rc.1 replaces no machine and restarts no database.
- **If your platform on 0.20.0-rc.1 has a Vault,** the upgrade restarts no voter, and applications cannot log in through the workload edge until the voters run the new chart. Plan one maintenance window: take a verified snapshot, upgrade, then use **Restart the voters** with three voters. With one voter delete the pod that the last stage of the run names and apply once more; Vault does not answer for about a minute. Before this, an application login with a SecretID ends after 32 days at most.
- The upgrade plan shows a move of the Vault chart only on a platform with a Vault, says what to do for one voter and for three, and names it under **What customers notice**.
