// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

//go:build !linux

package main

// systemMemory returns zero, since it can't tell how much memory there is.
func systemMemory() uint64 { return 0 }
