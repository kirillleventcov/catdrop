package transport

import go4mem "go4.org/mem"

// memBytes adapts a byte slice to the mem.RO that tailscale's key package
// takes, keeping the go4.org/mem import to one line.
func memBytes(b []byte) go4mem.RO { return go4mem.B(b) }
