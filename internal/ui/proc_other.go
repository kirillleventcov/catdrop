//go:build !unix

package ui

import "os/exec"

// detach does nothing here: a child stops when its stdin closes, which is
// how the app stops it everywhere.
func detach(cmd *exec.Cmd) {}
