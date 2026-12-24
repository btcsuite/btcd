// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package internal

import "errors"

// ErrInterruptRequested indicates that an operation was cancelled due to a
// user-requested interrupt.
var ErrInterruptRequested = errors.New("interrupt requested")
