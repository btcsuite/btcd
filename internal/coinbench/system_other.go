// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

//go:build !linux

package coinbench

import "time"

// cpuTime returns nothing, as there is no portable way to measure it.
func cpuTime() time.Duration { return 0 }

// dropCaches does nothing. Lookups that are meant to be cold aren't, then.
func dropCaches(string) error { return nil }
