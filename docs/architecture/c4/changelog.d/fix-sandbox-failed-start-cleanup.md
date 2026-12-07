## 2026-12-07: a failed sandbox start is deleted in up to three tries and not billed by its cleanup (#765, refs #721, no new element)

**What changed:** no container, component or relation.

- `cleanupFailedStartup` (`internal/platform/project/e2b_startup.go`): the delete of a sandbox whose create, resume
  or fork failed is tried up to three times, 1 s and then 2 s apart, each try at most 10 s, within the 30 s it had.
- `sandboxDeleteAt` is `sandboxEnd(..., read)` (`internal/platform/project/cloud_sandbox.go`): the cleanup ends the
  row without reading the sandbox first, so a pod that turned Ready after the start gave up does not make the row
  billable. Its `latestEnd`, which no caller set, is gone. A delete by the customer reads first, as before.
- `sandboxCreate`: a `StartupError` answers 503 with its phase, also for the sandbox that went while it started (404
  before), as `e2bCreate` does.
- `startupProgress` (`internal/cloud/sandbox/startup.go`): `CrashLoopBackOff` is a terminal runtime reason; no reason
  points at the sandbox's logs.
- Tests: `TestFailedStartDeleteIsTriedAgain`, `TestBothCreatesAnswerOneWayWhenTheSandboxGoesWhileItStarts`,
  `TestFailedCreateIsNotBilledWhenItsPodTurnsReadyAtTheCleanup` (`test/integration/sandbox_failed_start_test.go`),
  `TestStartupProgressReasons`, `TestStartupReasonsDoNotPointAtLogs`.

**Why:** the review of #683, collected in #721: one delete try left a sandbox behind on a short loss of the cluster,
the cleanup's own read could bill a failed create one minute, the two creates answered the same event with 404 and
503, and the reasons pointed at logs of a sandbox already deleted.

**Diagrams updated:** none; the text of "Cold project-built template create readiness" in `c4-code.md` and of
"Startup, cancellation and retention" in `sandbox-api-port.md`.
