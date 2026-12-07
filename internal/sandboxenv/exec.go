package sandboxenv

// What `sandbox-init -exec` answers with for what is not the command's own result: the contract between the portal
// (internal/cloud/sandbox, Service.Exec) and the sandbox runtime (cmd/sandbox-init).
const (
	ExecTimedOut = 124 // the command was killed at its limit
	ExecFailed   = 127 // the command could not be started; stderr then starts with ExecFailedPrefix
	// ExecFailedPrefix starts the one line sandbox-init writes when it could not start the command.
	ExecFailedPrefix = "sandbox-init: exec failed: "
	// ExecSupported is the exit code of `sandbox-init -ready -exec`, the portal's question whether a sandbox's runtime
	// has -exec. A runtime without it answers 0 or 1 (its ready check) or 2 (arguments it does not know).
	ExecSupported = 3
	// ExecUnknownPrefix starts what a sandbox-init without -exec writes, with exit code 2, when it is asked for it.
	ExecUnknownPrefix = "sandbox-init: unknown argument"
)
