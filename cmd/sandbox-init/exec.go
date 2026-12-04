package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/sandboxenv"
)

// runExec implements `sandbox-init -exec <limit> <argv...>`: it runs argv on this process's stdin, stdout and
// stderr and exits with its code. A command still running at limit is killed together with everything it started
// (its process group): the exec API of Kubernetes ends a call without ending the process, so a command the portal
// had answered "timed out" for went on running in the sandbox.
// ponytail: a process that leaves the group (setsid) outlives the kill; a cgroup per exec if that ever matters.
func runExec(limit time.Duration, argv []string) int {
	c := exec.Command(argv[0], argv[1:]...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		fmt.Fprintln(os.Stderr, sandboxenv.ExecFailedPrefix+err.Error())
		return sandboxenv.ExecFailed
	}
	done := make(chan struct{})
	go func() { _ = c.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(limit):
		_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		<-done
		return sandboxenv.ExecTimedOut
	}
	if ws, ok := c.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return c.ProcessState.ExitCode()
}
