// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

//go:build !linux && !darwin

package fastsync

import "math"

// freeSpace isn't implemented here, so it never stops a sync.
func freeSpace(string) (uint64, error) { return math.MaxUint64, nil }
