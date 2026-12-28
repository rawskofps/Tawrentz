//go:build !windows

package main

import "syscall"

// diskFree is how much room there is where dir is.
var diskFree = func(dir string) (int64, bool) {
	var s syscall.Statfs_t
	if syscall.Statfs(dir, &s) != nil {
		return 0, false
	}
	return int64(s.Bavail) * int64(s.Bsize), true
}
