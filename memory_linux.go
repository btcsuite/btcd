// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// systemMemory returns how many bytes of memory the machine has, or fewer if a
// cgroup limits this process, as in a container.  It returns zero if it can't tell.
func systemMemory() uint64 { return readMemory("/") }

// readMemory is systemMemory for the files below a root directory.
func readMemory(root string) uint64 {
	read := func(name string) string {
		data, _ := os.ReadFile(filepath.Join(root, name))
		return string(data)
	}

	var memory uint64
	for line := range strings.Lines(read("proc/meminfo")) {
		if kib, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			_, _ = fmt.Sscan(kib, &memory)
			memory *= 1024
		}
	}

	// A limit also holds for all cgroups below.  Without one, the file has a
	// word or a huge number.
	limit := func(name string) {
		var n uint64
		_, err := fmt.Sscan(read(name), &n)
		if err == nil && n > 0 {
			memory = min(memory, n)
		}
	}
	for line := range strings.Lines(read("proc/self/cgroup")) {
		// The fields are an ID, the controllers and the path.
		fields := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(fields) != 3 {
			continue
		}
		dir, file := "sys/fs/cgroup", "memory.max"
		switch fields[1] {
		case "":
		case "memory":
			dir += "/memory"
			file = "memory.limit_in_bytes"
		default:
			continue
		}
		path := filepath.Join("/", fields[2])
		for ; path != "/"; path = filepath.Dir(path) {
			limit(filepath.Join(dir, path, file))
		}
		limit(filepath.Join(dir, file))
	}

	return memory
}
