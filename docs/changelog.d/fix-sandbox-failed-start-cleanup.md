### Changed

- **Sandboxes: a create whose sandbox is deleted while it starts answers 503 on both routes** (#765, refs #721,
  `internal/platform/project/cloud_sandbox.go`; [managed-sandbox.md](docs/managed-sandbox.md#31-the-native-api)). The
  native create (the API, the customer console, the MCP tool `create_sandbox`) answered 404 `sandbox not found`, the
  SDK-compatible create 503 for the same event. Both now answer 503 `sandbox startup control-plane: sandbox disappeared
  during startup`, like every other start that does not succeed. Integration test
  `TestBothCreatesAnswerOneWayWhenTheSandboxGoesWhileItStarts`.

### Fixed

- **Sandboxes: the delete after a failed start is tried up to three times** (#765, refs #721,
  `internal/platform/project/e2b_startup.go`). It was one try with its error only logged: a moment without the cluster
  left the sandbox in the list, billed once it became ready. The tries are 1 s and then 2 s apart, each at most 10 s,
  all within 30 s, on every create, resume and fork that fails. Integration test `TestFailedStartDeleteIsTriedAgain`.
- **Sandboxes: a failed create is not billed when its pod turns ready just as the create gives up** (#765, refs #721,
  `internal/platform/project/cloud_sandbox.go`). The cleanup read the sandbox before it ended the row, and a pod Ready
  by then left the row `DELETED` with `runningSince`: one billed minute. The cleanup no longer reads it; only a Ready
  the start itself stored is billed, also when a check after Ready (the runtime pin of a template built in the project)
  fails first. Integration test `TestFailedCreateIsNotBilledWhenItsPodTurnsReadyAtTheCleanup`, on PostgreSQL;
  `TestRuntimeCreatePostgresPinFailureAfterReadyIsNotBilled` with `RUNTIME_CREATE_TEST_POSTGRES`.
- **Sandboxes: no startup reason points at the sandbox's logs, and a container in `CrashLoopBackOff` fails the start
  at once** (#765, refs #721, `internal/cloud/sandbox/startup.go`). The failed sandbox is deleted before the 503, so
  "inspect sandbox logs" sent the caller to logs that no longer exist; the reasons now name the template's start and
  ready commands, or say to try again. A container that exited and waits to be started again was reported as
  `image-pull: pulling image` until the pull budget ran out; it is now the terminal `runtime: container exited before
  readiness`, as an exit already was. Unit tests `TestStartupProgressReasons`, `TestStartupReasonsDoNotPointAtLogs`;
  the kubelet's `CrashLoopBackOff` status is planted, not seen on a cluster.
