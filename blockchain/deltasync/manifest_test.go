package deltasync

import (
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/stretchr/testify/require"
)

// TestUsableLastWindow checks that a manifest with the last window checked can
// be used, also if that window ends before its full size.
func TestUsableLastWindow(t *testing.T) {
	t.Parallel()

	rules := manifestRules{Window: 100}
	m := &manifest{
		Rules: rules, Top: 150, Txs: make([]uint32, 151),
		Checked: []int32{0, 1},
	}
	hashAt := func(int32) (*chainhash.Hash, error) {
		return new(chainhash.Hash), nil
	}
	require.NoError(t, m.usable(rules, 150, hashAt))

	// There is no window that starts above the newest block.
	m.Checked = []int32{2}
	require.ErrorIs(t, m.usable(rules, 150, hashAt), ErrCorrupt)
}
