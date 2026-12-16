//go:build !unix

package dropfs

// oNoFollow is nothing where the system has no such flag. openOwn's check
// before opening is then the only one.
const oNoFollow = 0
