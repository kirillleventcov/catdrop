package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// enableEscapes asks the console to act on escape sequences, which redraw the
// progress line and set colours. A console from before Windows 10 cannot, and
// would show them as text.
func enableEscapes(f *os.File) bool {
	h := windows.Handle(f.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) != nil {
		return false
	}
	return windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}
