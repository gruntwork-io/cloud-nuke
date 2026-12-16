//go:build !windows

package clouddriver

import (
	"os"
	"os/exec"
	"syscall"
)

// ownGroup has cmd start its process in a process group of its own, so killGroup reaches every
// process it starts too.
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killGroup kills every process in p's process group, which ownGroup made p's own.
func killGroup(p *os.Process) error {
	return syscall.Kill(-p.Pid, syscall.SIGKILL)
}
