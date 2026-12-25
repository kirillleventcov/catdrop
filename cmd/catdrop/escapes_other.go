//go:build !windows

package main

import "os"

// enableEscapes reports whether a terminal acts on escape sequences, which
// everywhere but on Windows it does.
func enableEscapes(*os.File) bool { return true }
