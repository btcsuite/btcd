// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package wire

import (
	"bytes"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// realBlocks returns the mainnet blocks of the test data.
func realBlocks(t testing.TB) [][]byte {
	files, err := filepath.Glob("testdata/block-*.blk")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	var blocks [][]byte
	for _, file := range files {
		raw, err := os.ReadFile(file)
		require.NoError(t, err)
		blocks = append(blocks, raw)
	}

	return blocks
}

// smallBlock returns the start of a real block, with only a few transactions.
func smallBlock(t testing.TB, raw []byte, txs int) []byte {
	var block MsgBlock
	require.NoError(t, block.Deserialize(bytes.NewReader(raw)))
	block.Transactions = block.Transactions[:txs]
	var buf bytes.Buffer
	require.NoError(t, block.Serialize(&buf))

	return buf.Bytes()
}

// checkParse compares ParseBlock with Deserialize, and returns whether they accept
// the block.
func checkParse(t require.TestingT, raw []byte) bool {
	var want MsgBlock
	r := bytes.NewReader(raw)
	wantErr := want.Deserialize(r)
	valid := wantErr == nil && r.Len() == 0 && len(raw) <= MaxBlockPayload

	got, err := ParseBlock(raw)
	require.Equal(t, valid, err == nil, "%v, but %v", wantErr, err)
	if !valid {
		return false
	}
	require.Equal(t, want.Header, got.Header)
	require.Len(t, got.Transactions, len(want.Transactions))
	got.Hash()
	for i, tx := range want.Transactions {
		require.Equal(t, tx, got.Transactions[i])
		require.Equal(t, tx.TxHash(), got.TxIDs[i])
		require.Equal(t, tx.WitnessHash(), got.WitnessIDs[i])
	}

	return true
}

func TestParseBlock(t *testing.T) {
	t.Parallel()

	for _, raw := range realBlocks(t) {
		require.True(t, checkParse(t, raw))
		require.False(t, checkParse(t, raw[:len(raw)-1]))
		require.False(t, checkParse(t, append(raw[:len(raw):len(raw)], 0)))
	}
}

// TestParseBlockDamaged compares the two parsers on blocks with random damage.
func TestParseBlockDamaged(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(1, 2))
	accepted, rejected := 0, 0
	for _, raw := range realBlocks(t) {
		small := smallBlock(t, raw, 12)
		for range 20000 {
			damaged := bytes.Clone(small)
			for range 1 + rng.IntN(3) {
				at := 80 + rng.IntN(len(damaged)-80)
				switch rng.IntN(4) {
				case 0:
					damaged[at] ^= 1 << rng.IntN(8)
				case 1:
					// These have a meaning in lengths.
					damaged[at] = byte(0xfc + rng.IntN(4))
				case 2:
					damaged[at] = byte(rng.IntN(3))
				case 3:
					damaged = append(damaged[:at],
						damaged[min(at+1+rng.IntN(4),
							len(damaged)):]...)
				}
				if len(damaged) < 90 {
					break
				}
			}
			if checkParse(t, damaged) {
				accepted++
			} else {
				rejected++
			}
		}
	}
	require.Greater(t, accepted, 1000)
	require.Greater(t, rejected, 1000)
}

func FuzzParseBlock(f *testing.F) {
	for _, raw := range realBlocks(f) {
		f.Add(smallBlock(f, raw, 3))
	}
	f.Fuzz(func(t *testing.T, raw []byte) { checkParse(t, raw) })
}

func BenchmarkParse(b *testing.B) {
	raw := realBlocks(b)[1]
	b.Run("Deserialize", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		b.ReportAllocs()
		for b.Loop() {
			var block MsgBlock
			if err := block.Deserialize(bytes.NewReader(raw)); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("ParseBlock", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		b.ReportAllocs()
		for b.Loop() {
			if _, err := ParseBlock(raw); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("ParseBlockAndHash", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		b.ReportAllocs()
		for b.Loop() {
			block, err := ParseBlock(raw)
			if err != nil {
				b.Fatal(err)
			}
			block.Hash()
		}
	})
}
