### Fixed

- Runner pools retire VMs that do not come online within five minutes, back off after repeated boot failures, and reclaim sustained idle surplus after refreshing GitHub demand.
- Runner pools drain when their GitHub group becomes public, the App installation is suspended or removed, or the project is disabled or suspended for billing. The pool card shows the cause and resume stays manual.
