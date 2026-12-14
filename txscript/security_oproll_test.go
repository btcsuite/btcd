// Copyright (c) 2026 The btcsuite developers.
// Use of this source code is governed by an ISC license in the LICENSE file.

package txscript

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestRollBottomAvoidsStackAllocation checks the high-depth stack operation
// reached by OP_ROLL in tapscript.
func TestRollBottomAvoidsStackAllocation(t *testing.T) {
	makeStack := func() *stack {
		s := &stack{}
		for range 999 {
			s.PushByteArray([]byte{1})
		}
		return s
	}

	bottom := makeStack()
	bottomAllocs := testing.AllocsPerRun(200, func() {
		if err := bottom.RollN(998); err != nil {
			t.Fatal(err)
		}
	})
	above := makeStack()
	aboveAllocs := testing.AllocsPerRun(200, func() {
		if err := above.RollN(997); err != nil {
			t.Fatal(err)
		}
	})

	require.Equal(t, int32(999), bottom.Depth())
	require.Equal(t, int32(999), above.Depth())
	require.Zero(t, aboveAllocs)
	require.Zero(t, bottomAllocs)
}
