//go:build unix

package dropfs

import "syscall"

// oNoFollow makes an open fail if the last element of the path is a symbolic
// link, instead of opening what the link points to.
const oNoFollow = syscall.O_NOFOLLOW
