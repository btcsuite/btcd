package blockchain

import (
	"bytes"
	"compress/bzip2"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// bip54VectorDir is the directory that contains the test vectors of BIP54. See
// the README.md file in that directory for where they come from.
const bip54VectorDir = "testdata/bip54"

// loadBIP54Vectors reads the BIP54 test vector file with the given name, which
// is decompressed first if it is a bzip2 file, and parses its JSON content into
// the passed target.
func loadBIP54Vectors(t *testing.T, fileName string, target interface{}) {
	t.Helper()

	file, err := os.Open(filepath.Join(bip54VectorDir, fileName))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, file.Close())
	}()

	var reader io.Reader = file
	if strings.HasSuffix(fileName, ".bz2") {
		reader = bzip2.NewReader(file)
	}

	require.NoError(t, json.NewDecoder(reader).Decode(target))
}

// decodeHex decodes the passed hex string.
func decodeHex(t *testing.T, hexStr string) []byte {
	t.Helper()

	rawBytes, err := hex.DecodeString(hexStr)
	require.NoError(t, err)

	return rawBytes
}

// decodeTx decodes the passed hex encoded transaction and makes sure there are
// no bytes left over.
func decodeTx(t *testing.T, txHex string) *btcutil.Tx {
	t.Helper()

	reader := bytes.NewReader(decodeHex(t, txHex))
	var tx wire.MsgTx
	require.NoError(t, tx.Deserialize(reader))
	require.Zero(t, reader.Len())

	return btcutil.NewTx(&tx)
}

// bip54TimestampVector is a node of the tree of block header chains that is
// used by the timestamp test vectors of BIP54. Each path from the root of the
// tree to a leaf is a test case.
type bip54TimestampVector struct {
	// BlockHeaders is a list of consecutive block headers that directly
	// follow the last block header of the parent node. The block headers
	// of the root node start with the mainnet genesis block.
	BlockHeaders []string `json:"block_headers"`

	// Extensions is the list of alternative continuations of the chain of
	// block headers. This is empty for a leaf.
	Extensions []*bip54TimestampVector `json:"extensions"`

	// Valid denotes whether the chain of block headers from the root to
	// this node is valid with BIP54 being enforced. This is only set for a
	// leaf.
	Valid *bool `json:"valid"`

	// Comment describes the test case. This is only set for a leaf.
	Comment string `json:"comment"`
}

// TestBIP54TimestampVectors runs the timestamp test vectors of BIP54, which
// are chains of mainnet block headers that are all valid without BIP54.
//
// NOTE: This test must not run in parallel, as the fake chains register
// themselves as the block clock of the deployments of the global chain
// parameters.
func TestBIP54TimestampVectors(t *testing.T) {
	var root bip54TimestampVector
	loadBIP54Vectors(t, "timestamps.json.bz2", &root)

	// The test vectors expect BIP54 to be enforced on mainnet, starting
	// with the first block after the genesis block.
	activeParams := consensusCleanupParams(chaincfg.MainNetParams)

	testCases := []struct {
		name   string
		params *chaincfg.Params
		active bool
	}{{
		name:   "consensus cleanup active",
		params: activeParams,
		active: true,
	}, {
		name:   "consensus cleanup not active",
		params: &chaincfg.MainNetParams,
		active: false,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			chain := newFakeChain(tc.params)

			// The very first block header of the vectors is the
			// genesis block, which is already part of the chain.
			genesisHeader := decodeHex(t, root.BlockHeaders[0])
			var genesisBuf bytes.Buffer
			err := tc.params.GenesisBlock.Header.Serialize(
				&genesisBuf,
			)
			require.NoError(t, err)
			require.Equal(t, genesisBuf.Bytes(), genesisHeader)

			root := root
			root.BlockHeaders = root.BlockHeaders[1:]

			numCases := runBIP54TimestampVector(
				t, chain, &root, chain.bestChain.Tip(),
				tc.active,
			)
			require.Equal(t, 9, numCases)
		})
	}
}

// runBIP54TimestampVector validates the block headers of the passed node of
// the tree of test vectors on top of the given previous node and then does the
// same for all the extensions of the node. It returns the number of test cases
// that were run.
func runBIP54TimestampVector(t *testing.T, chain *BlockChain,
	vector *bip54TimestampVector, prevNode *blockNode, active bool) int {

	isLeaf := len(vector.Extensions) == 0
	if isLeaf {
		require.NotNil(t, vector.Valid)
		require.NotEmpty(t, vector.Comment)
	}

	for idx, headerHex := range vector.BlockHeaders {
		var header wire.BlockHeader
		err := header.Deserialize(
			bytes.NewReader(decodeHex(t, headerHex)),
		)
		require.NoError(t, err)
		require.Equal(t, prevNode.hash, header.PrevBlock)

		// The proof of work of all block headers is valid, even that
		// of the ones that are invalid because of BIP54.
		err = CheckBlockHeaderSanity(
			&header, chain.chainParams.PowLimit, chain.timeSource,
			BFNone,
		)
		require.NoError(t, err)

		err = chain.checkBlockHeaderContext(
			&header, prevNode, BFNone, true,
		)

		// The only block header that is ever expected to be invalid is
		// the very last one of a test case, and only if BIP54 is
		// enforced.
		isLast := idx == len(vector.BlockHeaders)-1
		if active && isLeaf && isLast && !*vector.Valid {
			var ruleErr RuleError
			require.ErrorAs(t, err, &ruleErr, vector.Comment)
			require.Contains(
				t, []ErrorCode{
					ErrTimewarpAttack,
					ErrNegativeRetargetPeriod,
				}, ruleErr.ErrorCode, vector.Comment,
			)

			return 1
		}
		require.NoError(
			t, err, "height %d: %v", prevNode.height+1,
			vector.Comment,
		)

		prevNode = newBlockNode(&header, prevNode)
		chain.index.AddNode(prevNode)
	}

	if isLeaf {
		return 1
	}

	numCases := 0
	for _, extension := range vector.Extensions {
		numCases += runBIP54TimestampVector(
			t, chain, extension, prevNode, active,
		)
	}

	return numCases
}

// TestBIP54CoinbaseVectors runs the coinbase test vectors of BIP54, which are
// chains of mainnet blocks.
//
// NOTE: This test must not run in parallel, as the chains register themselves
// as the block clock of the deployments of the global chain parameters.
func TestBIP54CoinbaseVectors(t *testing.T) {
	var vectors []struct {
		BlockChain []string `json:"block_chain"`
		Valid      bool     `json:"valid"`
		Comment    string   `json:"comment"`
	}
	loadBIP54Vectors(t, "coinbases.json", &vectors)
	require.Len(t, vectors, 7)

	// The test vectors expect BIP54 to be enforced on mainnet, starting
	// with the first block after the genesis block.
	activeParams := consensusCleanupParams(chaincfg.MainNetParams)

	for _, vector := range vectors {
		t.Run(vector.Comment, func(t *testing.T) {
			blocks := make([]*btcutil.Block, len(vector.BlockChain))
			for idx, blockHex := range vector.BlockChain {
				block, err := btcutil.NewBlockFromBytes(
					decodeHex(t, blockHex),
				)
				require.NoError(t, err)

				blocks[idx] = block
			}

			// The first block is the genesis block, which is
			// already part of the chain.
			require.Equal(
				t, chaincfg.MainNetParams.GenesisHash,
				blocks[0].Hash(),
			)
			blocks = blocks[1:]

			// processBlocks processes all blocks on top of a new
			// chain with the given parameters and returns the
			// error of the first block that is rejected, together
			// with the index of that block.
			processBlocks := func(dbName string,
				params *chaincfg.Params) (int, error) {

				chain, teardown, err := chainSetup(
					dbName, params,
				)
				require.NoError(t, err)
				defer teardown()

				for idx, block := range blocks {
					_, _, err := chain.ProcessBlock(
						block, BFNone,
					)
					if err != nil {
						return idx, err
					}
				}

				return 0, nil
			}

			// With BIP54 being enforced, only the very last block
			// of a test case is ever expected to be invalid.
			idx, err := processBlocks("bip54active", activeParams)
			if vector.Valid {
				require.NoError(t, err)
			} else {
				// A lock time that is too high is rejected
				// because the transaction isn't finalized,
				// which is also the case without BIP54.
				var ruleErr RuleError
				require.ErrorAs(t, err, &ruleErr)
				require.Contains(
					t, []ErrorCode{
						ErrBadCoinbaseLockTime,
						ErrBadCoinbaseSequence,
						ErrUnfinalizedTx,
					}, ruleErr.ErrorCode,
				)
				require.Equal(t, len(blocks)-1, idx)
			}

			// BIP54 is a soft fork, so a chain that is valid with
			// it must also be valid without it. The same is true
			// for the chains that aren't valid with BIP54, unless
			// the coinbase transaction of the last block isn't
			// finalized.
			idx, err = processBlocks(
				"bip54inactive", &chaincfg.MainNetParams,
			)
			if vector.Valid {
				require.NoError(t, err)
			} else if err != nil {
				requireRuleError(t, err, ErrUnfinalizedTx)
				require.Equal(t, len(blocks)-1, idx)
			}
		})
	}
}

// TestBIP54SigOpsVectors runs the legacy signature operation limit test
// vectors of BIP54.
func TestBIP54SigOpsVectors(t *testing.T) {
	t.Parallel()

	var vectors []struct {
		SpentOutputs []string `json:"spent_outputs"`
		Tx           string   `json:"tx"`
		Valid        bool     `json:"valid"`
		Comment      string   `json:"comment"`
	}
	loadBIP54Vectors(t, "sigops.json.bz2", &vectors)
	require.Len(t, vectors, 39)

	for _, vector := range vectors {
		t.Run(vector.Comment, func(t *testing.T) {
			t.Parallel()

			tx := decodeTx(t, vector.Tx)
			txIns := tx.MsgTx().TxIn
			require.Len(t, vector.SpentOutputs, len(txIns))

			// The spent outputs are given in the order of the
			// inputs that spend them.
			view := NewUtxoViewpoint()
			for idx, txOutHex := range vector.SpentOutputs {
				txOutBytes := decodeHex(t, txOutHex)
				reader := bytes.NewReader(txOutBytes)

				var txOut wire.TxOut
				err := wire.ReadTxOut(reader, 0, 0, &txOut)
				require.NoError(t, err)
				require.Zero(t, reader.Len())

				prevOut := txIns[idx].PreviousOutPoint
				view.entries[prevOut] = NewUtxoEntry(
					&txOut, 1, false,
				)
			}

			err := CheckLegacySigOpsLimit(tx, view)
			if vector.Valid {
				require.NoError(t, err)

				return
			}

			requireRuleError(t, err, ErrTooManyLegacySigOps)
		})
	}
}

// TestBIP54TxSizeVectors runs the transaction size test vectors of BIP54.
func TestBIP54TxSizeVectors(t *testing.T) {
	t.Parallel()

	var vectors []struct {
		Tx      string `json:"tx"`
		Valid   bool   `json:"valid"`
		Comment string `json:"comment"`
	}
	loadBIP54Vectors(t, "txsize.json", &vectors)
	require.Len(t, vectors, 13)

	for _, vector := range vectors {
		t.Run(vector.Comment, func(t *testing.T) {
			t.Parallel()

			err := checkBIP54TxSize(decodeTx(t, vector.Tx))
			if vector.Valid {
				require.NoError(t, err)

				return
			}

			requireRuleError(t, err, ErrInvalidTxSize)
		})
	}
}
