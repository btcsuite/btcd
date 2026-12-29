// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package fastsync

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/btcsuite/btcd/netsync/blockfetch"
)

// speedsEvery is how often the log names the speed of each peer.
const speedsEvery = time.Minute

// speeds counts the bytes of the wanted blocks from each peer.
type speeds struct {
	since time.Time
	bytes map[blockfetch.PeerID]int
}

func (s *speeds) add(id blockfetch.PeerID, size int) {
	if s.bytes == nil {
		s.bytes = make(map[blockfetch.PeerID]int)
	}
	s.bytes[id] += size
}

// report returns the speeds since the last report, the fastest first. It returns an
// empty string if it is too early, or if there is nothing to say.
func (s *speeds) report(now time.Time) string {
	elapsed := now.Sub(s.since)
	if elapsed < speedsEvery {
		return ""
	}
	ids := slices.SortedFunc(maps.Keys(s.bytes),
		func(a, b blockfetch.PeerID) int {
			return cmp.Or(cmp.Compare(s.bytes[b], s.bytes[a]),
				cmp.Compare(a, b))
		})
	var parts []string
	for _, id := range ids {
		parts = append(parts, fmt.Sprintf("%.1f from peer %d",
			float64(s.bytes[id])/1e6/elapsed.Seconds(), id))
	}
	*s = speeds{since: now}
	if len(parts) == 0 {
		return ""
	}

	return "MB/s: " + strings.Join(parts, ", ")
}
