## 2026-12-29: a first install that is slow is tried again

**What changed:** An appliance that still boots or installs counts as waiting (`loadBalancer.waiting`), so `lbRetry` follows the end of `lbConverge` and each services sync that finds it so. It does not set `heldSince`. `lbConverge` logs one line when its time is over. The install line of an appliance waits up to an hour for dpkg's lock.

**Why:** After the 20 minutes of `lbConverge` only the services sync looked at such an appliance: one sync started the install and the next one brought the configuration. While the guest's own upgrade held dpkg's lock, every install ended with nothing installed.

**Diagrams updated:** none.
