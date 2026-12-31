//go:build !windows

package localpg

import (
	"os/exec"
	"syscall"
)

// detach keeps the watcher alive when this process's session ends.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
