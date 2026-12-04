## 2026-12-04: sandbox-init runs the portal's EXEC and kills it at its timeout (#674, refs #665, no new element)

**What changed:** no container, component or relation. The helper every sandbox pod mounts gets one mode more, and
the existing relation "Portal API to the sandbox cluster" (exec over the API server's WebSocket) uses it.

- `cmd/sandbox-init`: `sandbox-init -exec <limit> <argv...>` (`exec.go`) runs argv in a process group of its own on
  the exec's stdin, stdout and stderr, and at the limit kills the group and exits 124; a command it cannot start is
  exit 127 with one line on stderr. `sandbox-init -ready -exec` exits 3: the answer to "has this runtime -exec".
  `internal/sandboxenv/exec.go` holds these codes for both sides.
- `sandbox.Service.Exec` (`internal/cloud/sandbox/service.go`) asks that question once per sandbox, before its first
  command, and keeps the answer on the Sandbox CR (`proxcloud.io/exec-kill`, dropped by `armStartup` when a sandbox
  is started from a saved CR). With `-exec` the command runs under it and the call gets 5 s more than the command,
  so the answer of a killed command arrives: `context.DeadlineExceeded` with the result. Without it the command runs
  as it is, as before. Only the exits 3 and 0 to 2 are kept; a question that timed out, and a wrapped command that
  a replaced runtime answers with "unknown arguments", are `ErrExecNotRun` (503), and the second drops the kept
  answer.
- `sandboxExec` (`internal/platform/project/cloud_sandbox.go`) writes the 504 with `errors.details: {stdout, stderr,
  truncated}`. In the same change, with no part in the model: the native create's 503 names the startup phase, an
  explicit 0 for `cpu`, `memoryGiB` and `timeoutSeconds` and more than 2000 `tailLines` are refused.
- Tests: `TestRunExecKillsTheCommandAndWhatItStartedAtTheLimit`, `TestExecModeNeedsALimitAndACommandAndIsNeverPID1`,
  `TestExecAsksTheRuntimeOncePerSandbox`, `TestExecKeepsOnlyAnAnswerOfTheRuntime`,
  `TestExecDropsAnAnswerTheRuntimeNoLongerGives`, `TestExecReadsSandboxInitsAnswers`,
  `TestSavedStartupForgetsTheRuntimesAnswer`, `TestSandboxExecTimeoutCarriesTheOutputSoFar`.
- `docs/managed-sandbox.md` section 3.1.

**Why:** #665. `EXEC` answered 504 at the timeout while the command went on running in the sandbox: the exec API of
Kubernetes ends a call without ending its process, and nothing in the sandbox knew the deadline. The question to
the runtime is `-ready -exec` and not `-exec` alone because of the entry of 2026-11-08 ("sandbox-init runs the init
only as PID 1 without arguments"): a runtime older than that entry runs a second init on any argument but `-ready`,
and every later one answers `-ready -exec` with its ready check or with "unknown arguments". No command runs
twice: whether the runtime has the mode is never read from what a command wrote, and the one answer that is read
from a wrapped command's stderr ("unknown arguments", exit 2) only refuses that call and makes the next one ask.
The sandbox chart's runtime pin does not move here, so the kill starts on a node when its runtime image does.

**Diagrams updated:** none; in `c3-components.md` the helper node of the sandbox diagram now reads "read-only
snapshot and exec helper in every pod".
