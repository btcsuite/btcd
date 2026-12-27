// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package fastsync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestSpeeds checks the order, the unit, and that each period starts from zero.
func TestSpeeds(t *testing.T) {
	now := time.Unix(0, 0)
	s := speeds{since: now}
	s.add(3, 60e6)
	s.add(7, 500e6)
	s.add(7, 100e6)
	require.Empty(t, s.report(now.Add(speedsEvery-1)))
	now = now.Add(time.Minute)
	require.Equal(t, "MB/s: 10.0 from peer 7, 1.0 from peer 3", s.report(now))
	now = now.Add(2 * time.Minute)
	require.Empty(t, s.report(now))
	s.add(3, 60e6)
	require.Equal(t, "MB/s: 1.0 from peer 3", s.report(now.Add(time.Minute)))
}
