package execution

import "os/exec"

// stopProcessGroupOnCancel only bounds the wait on Windows: there is no SIGTERM
// to forward, so cancellation falls back to killing the provider process.
func stopProcessGroupOnCancel(command *exec.Cmd) {
	command.WaitDelay = environmentStopGracePeriod
}
