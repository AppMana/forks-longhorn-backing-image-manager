//go:build !windows

package exec

import (
	"os/exec"
	"syscall"
)

type processGroup struct{}

func startProcessGroup(cmd *exec.Cmd) (processGroup, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return processGroup{}, cmd.Start()
}

func (processGroup) close() {}

func (processGroup) kill(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	// First try the process group kill (Setpgid-based).
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	// Fallback: directly kill the process by PID in case the command
	// changed its process group or process group signal delivery failed.
	_ = cmd.Process.Kill()
}
