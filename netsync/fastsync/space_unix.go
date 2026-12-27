// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

//go:build linux || darwin

package fastsync

import "syscall"

// freeSpace returns the number of bytes that a user may still write to the disk
// with a directory.
func freeSpace(dir string) (uint64, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(dir, &s); err != nil {
		return 0, err
	}

	return s.Bavail * uint64(s.Bsize), nil
}
