//go:build !windows

package execution

import (
	"os/exec"
	"syscall"
)

// stopProcessGroupOnCancel sends SIGTERM to the command's whole process group
// on cancellation, so that a provider script and the tools it started can stop
// remote work, and kills the command after a grace period.
func stopProcessGroupOnCancel(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		return syscall.Kill(-command.Process.Pid, syscall.SIGTERM)
	}
	command.WaitDelay = environmentStopGracePeriod
}
