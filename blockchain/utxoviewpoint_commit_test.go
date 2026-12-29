package blockchain

import (
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
)

// TestUtxoViewpointCommit ensures that commit leaves every entry unmodified,
// however often it is called.  A reorganization calls it once for each block,
// and an entry that counts as modified is written to the database again.
func TestUtxoViewpointCommit(t *testing.T) {
	view := NewUtxoViewpoint()

	unmodified := wire.OutPoint{Index: 1}
	modified := wire.OutPoint{Index: 2}
	spent := wire.OutPoint{Index: 3}
	view.entries[unmodified] = &UtxoEntry{}
	view.entries[modified] = &UtxoEntry{packedFlags: tfModified}
	view.entries[spent] = &UtxoEntry{}
	view.entries[spent].Spend()

	for i := 0; i < 3; i++ {
		view.commit()

		if view.entries[spent] != nil {
			t.Fatalf("commit %d: spent entry is still there", i)
		}
		for _, op := range []wire.OutPoint{unmodified, modified} {
			if view.entries[op].isModified() {
				t.Fatalf("commit %d: entry %d is modified", i,
					op.Index)
			}
		}
	}
}
