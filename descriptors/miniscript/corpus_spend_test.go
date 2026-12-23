package miniscript

import (
	"bufio"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

const (
	// corpusAmount is the value of the output a corpus spend consumes.
	corpusAmount = int64(100_000)

	// corpusShards is the number of parallel subtests a corpus is split
	// into for each context.
	corpusShards = 8
)

var (
	// corpusSeed hashes to corpusPreimage.
	corpusSeed = []byte("corpus")

	// corpusPreimage is the preimage of every hash in the corpus, once
	// useKnownPreimage has replaced the digests.
	corpusPreimage = chainhash.HashB(corpusSeed)

	// corpusDigests maps a hash fragment to the digest of corpusPreimage.
	// The RIPEMD160 of a SHA256 is the HASH160 of what that was taken of.
	corpusDigests = map[string][]byte{
		f_sha256:    chainhash.HashB(corpusPreimage),
		f_hash256:   chainhash.DoubleHashB(corpusPreimage),
		f_ripemd160: address.Hash160(corpusSeed),
		f_hash160:   address.Hash160(corpusPreimage),
	}

	// corpusHash matches a hash fragment with a literal digest.
	corpusHash = regexp.MustCompile(
		`(sha256|hash256|ripemd160|hash160)\([0-9a-f]+\)`,
	)

	// corpusLocks are the time locks a corpus spend is tried with: the
	// largest relative and absolute lock of each kind. A transaction meets
	// time locks of one relative and one absolute kind only, so it takes
	// all four combinations to reach every branch.
	corpusLocks = []corpusLock{
		{sequence: 0xffff, lockTime: 499_999_999},
		{sequence: 0xffff, lockTime: 0xffffffff},
		{sequence: 1<<22 | 0xffff, lockTime: 499_999_999},
		{sequence: 1<<22 | 0xffff, lockTime: 0xffffffff},
	}
)

// corpusLock holds the time lock fields of a spending transaction.
type corpusLock struct {
	sequence uint32
	lockTime uint32
}

// useKnownPreimage replaces the digest of every hash fragment in the expression
// by the one of corpusPreimage, since the preimages of the digests in the
// corpus are not known. The script keeps its size and its structure.
func useKnownPreimage(expr string) string {
	return corpusHash.ReplaceAllStringFunc(expr, func(s string) string {
		name, _, _ := strings.Cut(s, "(")
		return fmt.Sprintf("%s(%x)", name, corpusDigests[name])
	})
}

// corpusAssets says what is available to satisfy an expression with, besides
// the time locks.
type corpusAssets struct {
	// missingKey is the identifier of the only key that cannot sign, or
	// empty if every key can.
	missingKey string

	// preimage is set if the preimage of the hashes is known.
	preimage bool
}

// corpusSpend is an output that pays to the script of a corpus expression.
type corpusSpend struct {
	node     *AST
	script   []byte
	pkScript []byte

	// leaf and controlBlock are only set in the P2TR context.
	leaf         txscript.TapLeaf
	controlBlock []byte

	// privKeys and keyNames map a key, as it is serialized in the script,
	// to its private key and its identifier.
	privKeys map[string]*btcec.PrivateKey
	keyNames map[string]string
}

// newCorpusSpend substitutes the keys of the expression and builds the output
// for its context: a P2WSH, a P2SH for the Legacy context, or a P2TR with the
// script as its only leaf and an internal key that never signs.
func newCorpusSpend(t *testing.T, node *AST) *corpusSpend {
	t.Helper()

	s := &corpusSpend{
		node:     node,
		privKeys: make(map[string]*btcec.PrivateKey),
		keyNames: make(map[string]string),
	}
	err := node.ApplyVars(func(id string) ([]byte, error) {
		// A hash is a literal that resolves itself.
		if len(id) > 1 {
			return nil, nil
		}

		priv, pub := btcec.PrivKeyFromBytes([]byte(id))
		key := pub.SerializeCompressed()
		if node.ctx == P2TR {
			key = schnorr.SerializePubKey(pub)
		}
		s.privKeys[string(key)] = priv
		s.keyNames[string(key)] = id

		return key, nil
	})
	require.NoError(t, err)

	s.script, err = node.Script()
	require.NoError(t, err)

	builder := txscript.NewScriptBuilder()
	switch node.ctx {
	case P2WSH:
		builder.AddOp(txscript.OP_0)
		builder.AddData(chainhash.HashB(s.script))

	case Legacy:
		builder.AddOp(txscript.OP_HASH160)
		builder.AddData(address.Hash160(s.script))
		builder.AddOp(txscript.OP_EQUAL)

	case P2TR:
		_, internalKey := btcec.PrivKeyFromBytes([]byte("internal"))
		s.leaf = txscript.NewBaseTapLeaf(s.script)
		tree := txscript.AssembleTaprootScriptTree(s.leaf)
		root := tree.RootNode.TapHash()
		builder.AddOp(txscript.OP_1)
		builder.AddData(schnorr.SerializePubKey(
			txscript.ComputeTaprootOutputKey(internalKey, root[:]),
		))

		block := tree.LeafMerkleProofs[0].ToControlBlock(internalKey)
		s.controlBlock, err = block.ToBytes()
		require.NoError(t, err)
	}
	s.pkScript, err = builder.Script()
	require.NoError(t, err)

	return s
}

// satisfy returns the witness the satisfier finds with the given assets in a
// transaction with the given time locks, which signs through the callback.
func (s *corpusSpend) satisfy(assets corpusAssets, lock corpusLock,
	sign func(pubKey []byte) []byte) (wire.TxWitness, error) {

	return s.node.Satisfy(&Satisfier{
		Sign: func(pubKey []byte) ([]byte, bool) {
			if s.keyNames[string(pubKey)] == assets.missingKey {
				return nil, false
			}

			return sign(pubKey), true
		},
		Preimage: func(string, []byte) ([]byte, bool) {
			return corpusPreimage, assets.preimage
		},
		CheckOlder: func(lockTime uint32) (bool, error) {
			return CheckOlder(lockTime, 2, lock.sequence), nil
		},
		CheckAfter: func(lockTime uint32) (bool, error) {
			return CheckAfter(
				lockTime, lock.lockTime, lock.sequence,
			), nil
		},
	})
}

// spend signs a transaction that spends the output with the given assets and
// time locks, and executes it. The witness has to leave exactly one true
// element on the stack, and must not exceed the sizes computed for the
// expression.
func (s *corpusSpend) spend(t *testing.T, assets corpusAssets,
	lock corpusLock) {

	t.Helper()

	tx := wire.NewMsgTx(2)
	tx.LockTime = lock.lockTime
	tx.AddTxIn(&wire.TxIn{Sequence: lock.sequence})
	tx.AddTxOut(wire.NewTxOut(
		corpusAmount-1000, []byte{txscript.OP_RETURN},
	))
	prevOuts := txscript.NewCannedPrevOutputFetcher(
		s.pkScript, corpusAmount,
	)
	sigHashes := txscript.NewTxSigHashes(tx, prevOuts)

	witness, err := s.satisfy(assets, lock, func(pubKey []byte) []byte {
		var (
			priv = s.privKeys[string(pubKey)]
			sig  []byte
			err  error
		)
		switch s.node.ctx {
		case P2WSH:
			sig, err = txscript.RawTxInWitnessSignature(
				tx, sigHashes, 0, corpusAmount, s.script,
				txscript.SigHashAll, priv,
			)

		case Legacy:
			sig, err = txscript.RawTxInSignature(
				tx, 0, s.script, txscript.SigHashAll, priv,
			)

		case P2TR:
			sig, err = txscript.RawTxInTapscriptSignature(
				tx, sigHashes, 0, corpusAmount, s.pkScript,
				s.leaf, txscript.SigHashDefault, priv,
			)
		}
		require.NoError(t, err)

		return sig
	})
	require.NoError(t, err)

	maxSize, err := s.node.MaxSatisfactionSize()
	require.NoError(t, err)
	require.LessOrEqual(t, witnessSize(witness), maxSize)

	switch s.node.ctx {
	case P2WSH:
		tx.TxIn[0].Witness = append(witness, s.script)

	case Legacy:
		builder := txscript.NewScriptBuilder()
		for _, element := range witness {
			builder.AddData(element)
		}
		tx.TxIn[0].SignatureScript, err = builder.AddData(
			s.script,
		).Script()
		require.NoError(t, err)

	case P2TR:
		tx.TxIn[0].Witness = append(
			witness, s.script, s.controlBlock,
		)
	}

	// Checking an empty signature deletes every OP_0 from a legacy script. A
	// script that contains one is still valid to spend that way, but not
	// standard, so the policy flag against it cannot be set.
	flags := txscript.StandardVerifyFlags
	if s.node.ctx == Legacy {
		flags &^= txscript.ScriptVerifyConstScriptCode
	}

	engine, err := txscript.NewEngine(
		s.pkScript, tx, 0, flags, nil, sigHashes, corpusAmount, prevOuts,
	)
	require.NoError(t, err)

	// The element counts only hold for a sane expression: they model the
	// non-malleable dissatisfactions, and the satisfier may have to take
	// another one otherwise. They are not checked in the Legacy context,
	// for which the engine also keeps a copy of the stack for the redeem
	// script.
	checkStack := s.node.ctx != Legacy && s.node.IsSane() == nil
	if checkStack {
		require.LessOrEqual(t, len(witness), s.node.maxWitnessSize())
	}

	// The engine also runs the output script, and a witness program takes
	// two elements regardless of the expression.
	maxStack := max(2, s.node.maxExecStackSize())
	for done := false; !done; {
		done, err = engine.Step()
		require.NoError(t, err)

		if checkStack {
			require.LessOrEqual(t, len(engine.GetStack())+
				len(engine.GetAltStack()), maxStack)
		}
	}
	require.NoError(t, engine.CheckErrorCondition(true))
}

// spendAll spends the output in every distinct way the satisfier finds with and
// without the preimage, and with and without the given key, for every
// combination of time locks. It returns the number of distinct witnesses.
func (s *corpusSpend) spendAll(t *testing.T, missingKey string) int {
	t.Helper()

	// The placeholder signatures name their key, so two equal witnesses
	// take the same path with the same signers.
	placeholder := func(pubKey []byte) []byte {
		return append([]byte("signature of "), pubKey...)
	}

	seen := make(map[string]struct{})
	for _, missingKey := range []string{"", missingKey} {
		for _, preimage := range []bool{true, false} {
			for _, lock := range corpusLocks {
				assets := corpusAssets{
					missingKey: missingKey,
					preimage:   preimage,
				}
				witness, err := s.satisfy(
					assets, lock, placeholder,
				)
				if err != nil {
					continue
				}

				id := fmt.Sprintf("%x", [][]byte(witness))
				if _, ok := seen[id]; ok {
					continue
				}
				seen[id] = struct{}{}

				s.spend(t, assets, lock)
			}
		}
	}

	return len(seen)
}

// readCorpus returns the expressions of a corpus file, which are in the first
// column below a header.
func readCorpus(t *testing.T, file string) []string {
	t.Helper()

	f, err := os.Open(file)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, f.Close())
	}()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	require.True(t, scanner.Scan())

	var exprs []string
	for scanner.Scan() {
		expr, _, _ := strings.Cut(scanner.Text(), "\t")
		exprs = append(exprs, expr)
	}
	require.NoError(t, scanner.Err())
	require.NotEmpty(t, exprs)

	return exprs
}

// corpusStats counts what became of the expressions of a corpus.
type corpusStats struct {
	parsed, sane, spent, witnesses atomic.Int64
}

// spendCorpusExpr spends an output of the expression, if it has a satisfaction,
// and leaves out the key with the given number where that is possible.
func spendCorpusExpr(t *testing.T, expr string, ctx Context, missing int,
	stats *corpusStats) {

	t.Helper()

	node, err := ParseInsane(useKnownPreimage(expr), ctx)
	if err != nil {
		return
	}
	stats.parsed.Add(1)

	// A spend over a resource limit fails for a good reason.
	if node.validSatisfactions() != nil {
		return
	}

	missingKey := ""
	if keys := node.Keys(); len(keys) > 0 {
		missingKey = keys[missing%len(keys)]
	}

	isSane := node.IsSane() == nil
	witnesses := newCorpusSpend(t, node).spendAll(t, missingKey)
	if isSane {
		stats.sane.Add(1)
		require.Positive(t, witnesses, expr)
	}
	if witnesses > 0 {
		stats.spent.Add(1)
		stats.witnesses.Add(int64(witnesses))
	}
}

// TestSpendCorpus runs every witness the satisfier produces for the expressions
// of the rust-miniscript corpora through the script engine, in all three
// contexts. Unlike TestExecuteKeyOnlyCorpus it includes the expressions with
// time locks and hashes, and the witnesses that make do without a key or
// without the preimage.
//
// An expression that is sane has to have a witness. One that isn't may have
// none, but if the satisfier finds one it has to be valid, unless the
// expression exceeds a resource limit.
func TestSpendCorpus(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		file string
		ctx  Context
	}{{
		file: "testdata/props_from_rust.tsv",
		ctx:  P2WSH,
	}, {
		file: "testdata/props_from_rust.tsv",
		ctx:  Legacy,
	}, {
		file: "testdata/props_from_rust_tap.tsv",
		ctx:  P2TR,
	}} {

		t.Run(tc.ctx.String(), func(t *testing.T) {
			t.Parallel()

			exprs := readCorpus(t, tc.file)

			var stats corpusStats
			t.Cleanup(func() {
				t.Logf("parsed %d of %d expressions, %d of "+
					"them sane, and spent %d with %d "+
					"witnesses", stats.parsed.Load(),
					len(exprs), stats.sane.Load(),
					stats.spent.Load(),
					stats.witnesses.Load())
				require.Positive(t, stats.sane.Load())
			})

			// Every expression leaves out another key, since doing
			// so for each key of each expression takes too long.
			spendShard := func(t *testing.T, shard int) {
				t.Parallel()

				for i := shard; i < len(exprs); i +=
					corpusShards {

					spendCorpusExpr(
						t, exprs[i], tc.ctx, i, &stats,
					)
				}
			}
			for shard := range corpusShards {
				t.Run(strconv.Itoa(shard), func(t *testing.T) {
					spendShard(t, shard)
				})
			}
		})
	}
}
