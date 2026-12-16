//go:build unix

package ui

import (
	"os/exec"
	"syscall"
)

// detach puts the child in a process group of its own, so that Ctrl-C in the
// terminal reaches the app alone, and the app stops each child in order.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
