// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestReadMemory ensures that the lowest limit counts, for both versions of
// cgroups.
func TestReadMemory(t *testing.T) {
	const meminfo = "MemTotal:       16000000 kB\nMemFree:  5 kB\n"
	for _, test := range []struct {
		name  string
		files map[string]string
		want  uint64
	}{
		{"unknown", nil, 0},
		{"no cgroup", map[string]string{"proc/meminfo": meminfo},
			16000000 * 1024},
		{"no limit", map[string]string{
			"proc/meminfo":               meminfo,
			"proc/self/cgroup":           "0::/a\n",
			"sys/fs/cgroup/a/memory.max": "max\n",
		}, 16000000 * 1024},
		{"limit of a parent", map[string]string{
			"proc/meminfo":                 meminfo,
			"proc/self/cgroup":             "0::/a/b\n",
			"sys/fs/cgroup/a/memory.max":   "4000000000\n",
			"sys/fs/cgroup/a/b/memory.max": "max\n",
		}, 4000000000},
		{"container", map[string]string{
			"proc/meminfo":             meminfo,
			"proc/self/cgroup":         "0::/\n",
			"sys/fs/cgroup/memory.max": "3000000000\n",
		}, 3000000000},
		{"version 1", map[string]string{
			"proc/meminfo":     meminfo,
			"proc/self/cgroup": "5:cpu:/x\n4:memory:/a\n",
			"sys/fs/cgroup/memory/memory.limit_in_bytes":   "9223372036854771712\n",
			"sys/fs/cgroup/memory/a/memory.limit_in_bytes": "2000000000\n",
		}, 2000000000},
	} {
		root := t.TempDir()
		for name, content := range test.files {
			path := filepath.Join(root, name)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		}
		require.Equal(t, test.want, readMemory(root), test.name)
	}
	require.NotZero(t, systemMemory())
}
