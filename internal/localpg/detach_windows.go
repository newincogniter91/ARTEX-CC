package localpg

import (
	"os/exec"
	"syscall"
)

// detach gives the watcher a hidden console of its own, which pg_ctl inherits,
// and keeps it out of this process's Ctrl+C group.
func detach(cmd *exec.Cmd) {
	const createNoWindow = 0x08000000
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow | syscall.CREATE_NEW_PROCESS_GROUP}
}
