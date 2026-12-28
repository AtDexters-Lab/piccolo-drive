//go:build !windows

package small

import (
	"os/exec"
	"syscall"
)

func quietly(cmd *exec.Cmd) {}

func start(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	syscall.Setpriority(syscall.PRIO_PROCESS, cmd.Process.Pid, 19)
	return nil
}
