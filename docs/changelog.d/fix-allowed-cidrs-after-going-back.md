### Fixed

- **Allowed CIDRs** that were changed on 0.19.1, after going back or while both releases ran, are no longer replaced by the older list at the next upgrade: a removed address stays removed. An address added there can still be dropped, so check the lists after the upgrade.
- The guide for going back to 0.19.1 says how to remove a database parameter or backup schedule that stays after it was removed.
