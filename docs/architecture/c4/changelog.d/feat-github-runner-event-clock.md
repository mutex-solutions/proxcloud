## 2026-12-31: Job minutes from the job events

**What changed**
- On a site whose record has a measured S1(l) `pass` on every node, the billable interval of a job that starts before the review ends runs from the start event's `runnerAssignTime` to the completion event's `finishTime`. The two events may come in different deliveries. The recorder joins them by scale set, runner, repository, run, job and request, and by the pool's GitHub grant. The slot keeps the verdict of the site with the start, so a completion after the review or after a restart still ends the interval, and a job that began in a trial never gets one.
- GitHub's clock may differ from the portal's by up to two minutes. The portal's clock enters no bill.
- The key that stops double billing uses the existing hash of organization and repository, the same for `repo` and `org/repo`; the events carry no repository ID. The key of the one-job registration is the runner number within the GitHub App's installation, because each organization numbers its own runners. LOST precedence, the deadline cut, the one-time correction of a zero and zero for a missing time are unchanged.

**Why**
- Every job was archived at zero minutes, because the meter waited for a second record of the job that the App's rights cannot read. GitHub's own events carry both times.

**Diagrams updated:** none; the text of c4-code.md (C4.3) names the two times.
