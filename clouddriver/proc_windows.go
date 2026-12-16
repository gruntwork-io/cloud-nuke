//go:build windows

package clouddriver

import (
	"os"
	"os/exec"
)

// ownGroup does nothing on Windows, which has no process groups to kill.
func ownGroup(*exec.Cmd) {}

// killGroup kills p, and on Windows nothing it started.
func killGroup(p *os.Process) error {
	return p.Kill()
}
