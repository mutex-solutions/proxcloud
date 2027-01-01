## 2026-12-31: Check the access of open streams and consoles again

**What changed:** The event stream asks for the membership and the credential again before an event (when the last answer is more than 5 seconds old) and at each heartbeat, and ends with the access token or API token that opened it. A console token names the person it was given to; the console proxy checks their permission when the console opens and every 15 seconds while it is open, and closes it when the check gives no answer within 5 seconds. Both refuse a person whose account is being deleted.

**Why:** Both were checked only at the start, so they outlived a removal from the project. The checks read the database, so a change made on another API replica counts too.

**Diagrams updated:** none (route table in `c2-containers.md`).
