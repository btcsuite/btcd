package descriptors

import (
	"bufio"
	"encoding/hex"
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
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/descriptors/miniscript"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

const (
	// corpusAmount is the value of the output a corpus spend consumes.
	corpusAmount = int64(100_000)

	// corpusShards is the number of parallel subtests the miniscript corpus
	// is split into for each output type.
	corpusShards = 8
)

var (
	// corpusSeed hashes to corpusPreimage.
	corpusSeed = []byte("corpus")

	// corpusPreimage is the preimage of every hash in the miniscript
	// corpus, once its digests are replaced.
	corpusPreimage = chainhash.HashB(corpusSeed)

	// corpusDigests maps a hash fragment to the digest of corpusPreimage.
	// The RIPEMD160 of a SHA256 is the HASH160 of what that was taken of.
	corpusDigests = map[string][]byte{
		"sha256":    chainhash.HashB(corpusPreimage),
		"hash256":   chainhash.DoubleHashB(corpusPreimage),
		"ripemd160": address.Hash160(corpusSeed),
		"hash160":   address.Hash160(corpusPreimage),
	}

	// corpusHash matches a hash fragment with a literal digest, corpusKey a
	// key of the miniscript corpus, and corpusXpub one of the descriptor
	// corpus.
	corpusHash = regexp.MustCompile(
		`(sha256|hash256|ripemd160|hash160)\([0-9a-f]+\)`,
	)
	corpusKey  = regexp.MustCompile(`\b[A-Z]\b`)
	corpusXpub = regexp.MustCompile(`xpub[1-9A-HJ-NP-Za-km-z]+`)

	// corpusLocks are the time locks a corpus spend is tried with: the
	// largest relative and absolute lock of each kind. A transaction meets
	// time locks of one relative and one absolute kind only.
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
// by the one of corpusPreimage, since the preimages of those in the corpus
// are not known.
func useKnownPreimage(expr string) string {
	return corpusHash.ReplaceAllStringFunc(expr, func(s string) string {
		name, _, _ := strings.Cut(s, "(")
		return fmt.Sprintf("%s(%x)", name, corpusDigests[name])
	})
}

// corpusAssets says what is available to plan a spend with, besides the time
// locks.
type corpusAssets struct {
	// missingKey is the definite string of the only key that cannot sign in
	// a script, or empty if every key can.
	missingKey string

	// keyPath is set if the internal key of a tr() can sign.
	keyPath bool

	// lock holds the time locks.
	lock corpusLock
}

// corpusSpend is the output of a corpus descriptor at one derivation.
type corpusSpend struct {
	d        *Descriptor
	mp, idx  uint32
	pkScript []byte

	// scriptCode is the script an ECDSA signature commits to. It is not set
	// for a tr().
	scriptCode []byte

	// leaves and root are the leaves of a tr() by their hash and the merkle
	// root of its script tree, which is empty without one.
	leaves map[string]txscript.TapLeaf
	root   []byte

	// privKey returns the private key of a definite key string.
	privKey func(t *testing.T, key string) *btcec.PrivateKey
}

// newCorpusSpend derives the output of the descriptor at the given indices.
func newCorpusSpend(t *testing.T, d *Descriptor, mp, idx uint32,
	privKey func(*testing.T, string) *btcec.PrivateKey) *corpusSpend {

	t.Helper()

	s := &corpusSpend{d: d, mp: mp, idx: idx, privKey: privKey}

	encoded, err := d.AddressAt(&chaincfg.MainNetParams, mp, idx)
	require.NoError(t, err)
	addr, err := address.DecodeAddress(encoded, &chaincfg.MainNetParams)
	require.NoError(t, err)
	s.pkScript, err = txscript.PayToAddrScript(addr)
	require.NoError(t, err)

	if d.DescType() != DescTypeTr {
		s.scriptCode, err = d.ScriptCodeAt(mp, idx)
		require.NoError(t, err)

		return s
	}

	if tree := d.root.tapTree; tree != nil {
		leaves, root, err := d.collectLeafPlans(tree, mp, idx)
		require.NoError(t, err)

		s.root = root[:]
		s.leaves = make(map[string]txscript.TapLeaf)
		for _, leaf := range leaves {
			tapLeaf := txscript.NewBaseTapLeaf(leaf.script)
			hash := tapLeaf.TapHash()
			s.leaves[hex.EncodeToString(hash[:])] = tapLeaf
		}
	}

	return s
}

// definiteKeys returns the keys of the descriptor the way the lookups name
// them.
func (s *corpusSpend) definiteKeys() []string {
	keys := make([]string, len(s.d.keys))
	for i, key := range s.d.keys {
		keys[i] = key.definiteString(s.mp, s.idx)
	}

	return keys
}

// plan plans a spend with the given assets.
func (s *corpusSpend) plan(assets corpusAssets) (*Plan, error) {
	version := int32(2)

	return s.d.PlanAt(s.mp, s.idx, Assets{
		LookupEcdsaSig: func(key string) bool {
			return key != assets.missingKey
		},
		LookupTapKeySpendSig: func(string) (uint32, bool) {
			return 64, assets.keyPath
		},
		LookupTapLeafScriptSig: func(key, _ string) (uint32, bool) {
			return 64, key != assets.missingKey
		},
		LookupPreimage: func(string, []byte) bool {
			return true
		},
		TxVersion:       &version,
		TxLockTime:      &assets.lock.lockTime,
		TxInputSequence: &assets.lock.sequence,
	})
}

// spend completes the plan with real signatures and executes the transaction.
// The satisfaction must not exceed the planned sizes, which are exact for a
// tr(), since only ECDSA signatures vary in size.
func (s *corpusSpend) spend(t *testing.T, plan *Plan, assets corpusAssets) {
	t.Helper()

	tx := wire.NewMsgTx(2)
	tx.LockTime = assets.lock.lockTime
	tx.AddTxIn(&wire.TxIn{Sequence: assets.lock.sequence})
	tx.AddTxOut(wire.NewTxOut(
		corpusAmount-1000, []byte{txscript.OP_RETURN},
	))
	prevOuts := txscript.NewCannedPrevOutputFetcher(
		s.pkScript, corpusAmount,
	)
	sigHashes := txscript.NewTxSigHashes(tx, prevOuts)

	descType := s.d.DescType()
	result, err := plan.Satisfy(&Satisfier{
		LookupEcdsaSig: func(key string) ([]byte, bool) {
			// The plan must not ask for more than it was promised.
			if key == assets.missingKey {
				return nil, false
			}

			var (
				priv = s.privKey(t, key)
				sig  []byte
				err  error
			)
			switch descType {
			case DescTypeBare, DescTypePkh, DescTypeSh:
				sig, err = txscript.RawTxInSignature(
					tx, 0, s.scriptCode,
					txscript.SigHashAll, priv,
				)

			default:
				sig, err = txscript.RawTxInWitnessSignature(
					tx, sigHashes, 0, corpusAmount,
					s.scriptCode, txscript.SigHashAll,
					priv,
				)
			}
			require.NoError(t, err)

			return sig, true
		},
		LookupTapKeySpendSig: func() ([]byte, bool) {
			if !assets.keyPath {
				return nil, false
			}

			sig, err := txscript.RawTxInTaprootSignature(
				tx, sigHashes, 0, corpusAmount, s.pkScript,
				s.root, txscript.SigHashDefault,
				s.privKey(t, s.definiteKeys()[0]),
			)
			require.NoError(t, err)

			return sig, true
		},
		LookupTapLeafScriptSig: func(key, hash string) ([]byte, bool) {
			if key == assets.missingKey {
				return nil, false
			}

			leaf, ok := s.leaves[hash]
			require.True(t, ok)
			sig, err := txscript.RawTxInTapscriptSignature(
				tx, sigHashes, 0, corpusAmount, s.pkScript,
				leaf, txscript.SigHashDefault,
				s.privKey(t, key),
			)
			require.NoError(t, err)

			return sig, true
		},
		LookupPreimage: func(string, []byte) ([]byte, bool) {
			return corpusPreimage, true
		},
	})
	require.NoError(t, err)

	tx.TxIn[0].SignatureScript = result.ScriptSig
	tx.TxIn[0].Witness = result.Witness

	scriptSigSize := uint64(len(result.ScriptSig) +
		wire.VarIntSerializeSize(uint64(len(result.ScriptSig))))
	require.LessOrEqual(t, scriptSigSize, plan.ScriptSigSize())

	witnessSize := uint64(0)
	if len(result.Witness) > 0 {
		witnessSize = uint64(tx.TxIn[0].Witness.SerializeSize())
	}
	require.LessOrEqual(t, witnessSize, plan.WitnessSize())
	if descType == DescTypeTr {
		require.Equal(t, plan.WitnessSize(), witnessSize)
	}

	// Checking an empty signature deletes every OP_0 from a legacy script. A
	// script that contains one is still valid to spend that way, but not
	// standard, so the policy flag against it cannot be set.
	flags := txscript.StandardVerifyFlags
	if descType == DescTypeSh {
		flags &^= txscript.ScriptVerifyConstScriptCode
	}

	engine, err := txscript.NewEngine(
		s.pkScript, tx, 0, flags, nil, sigHashes, corpusAmount, prevOuts,
	)
	require.NoError(t, err)
	require.NoError(t, engine.Execute())
}

// placeholder completes the plan with signatures that name their key instead of
// real ones, so two equal results take the same path with the same signers.
func (s *corpusSpend) placeholder(t *testing.T, plan *Plan) string {
	t.Helper()

	schnorrSig := func(key string) []byte {
		return append(chainhash.HashB([]byte(key)), make([]byte, 32)...)
	}
	result, err := plan.Satisfy(&Satisfier{
		LookupEcdsaSig: func(key string) ([]byte, bool) {
			return []byte(key), true
		},
		LookupTapKeySpendSig: func() ([]byte, bool) {
			return schnorrSig("key path"), true
		},
		LookupTapLeafScriptSig: func(key, _ string) ([]byte, bool) {
			return schnorrSig(key), true
		},
		LookupPreimage: func(string, []byte) ([]byte, bool) {
			return corpusPreimage, true
		},
	})
	require.NoError(t, err)

	return fmt.Sprintf("%x %x", result.ScriptSig, result.Witness)
}

// spendAll spends the output in every distinct way that is planned without one
// of the given keys, of which an empty one stands for no missing key, for every
// combination of time locks, and with or without the key path. It returns the
// number of distinct spends.
func (s *corpusSpend) spendAll(t *testing.T, missingKeys []string,
	keyPaths ...bool) int {

	t.Helper()

	seen := make(map[string]struct{})
	for _, missingKey := range missingKeys {
		for _, keyPath := range keyPaths {
			for _, lock := range corpusLocks {
				assets := corpusAssets{
					missingKey: missingKey,
					keyPath:    keyPath,
					lock:       lock,
				}
				plan, err := s.plan(assets)
				if err != nil {
					continue
				}

				id := s.placeholder(t, plan)
				if _, ok := seen[id]; ok {
					continue
				}
				seen[id] = struct{}{}

				s.spend(t, plan, assets)
			}
		}
	}

	return len(seen)
}

// corpusExtendedKey returns the extended private key that stands in for an
// extended public key of the descriptor corpus.
func corpusExtendedKey(t *testing.T, xpub string) *hdkeychain.ExtendedKey {
	t.Helper()

	key, err := hdkeychain.NewMaster(
		chainhash.HashB([]byte(xpub)), &chaincfg.MainNetParams,
	)
	require.NoError(t, err)

	return key
}

// readCorpus returns the distinct values of the first column of a corpus file,
// in order.
func readCorpus(t *testing.T, file string) []string {
	t.Helper()

	f, err := os.Open(file)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, f.Close())
	}()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)

	var (
		exprs []string
		seen  = make(map[string]struct{})
	)
	for scanner.Scan() {
		expr, _, _ := strings.Cut(scanner.Text(), "\t")
		if _, ok := seen[expr]; ok || expr == "" {
			continue
		}
		seen[expr] = struct{}{}
		exprs = append(exprs, expr)
	}
	require.NoError(t, scanner.Err())
	require.NotEmpty(t, exprs)

	return exprs
}

// TestSpendDescriptorCorpus plans, signs and executes spends of every
// descriptor of the rust-miniscript corpus, on every multipath path. The
// private keys of the corpus are not known, so every extended key is replaced
// by a private one, and the lookups derive the key they sign with from the key
// string alone.
func TestSpendDescriptorCorpus(t *testing.T) {
	t.Parallel()

	const file = "testdata/descriptors_from_rust.tsv"
	for _, expr := range readCorpus(t, file) {
		t.Run(expr, func(t *testing.T) {
			t.Parallel()

			// The lookups name a key by its public form.
			master := make(map[string]*hdkeychain.ExtendedKey)
			private := corpusXpub.ReplaceAllStringFunc(
				expr, func(xpub string) string {
					key := corpusExtendedKey(t, xpub)
					public, err := key.Neuter()
					require.NoError(t, err)
					master[public.String()] = key

					return key.String()
				},
			)

			privKey := func(t *testing.T,
				key string) *btcec.PrivateKey {

				t.Helper()

				if _, rest, ok := strings.Cut(key, "]"); ok {
					key = rest
				}
				path := strings.Split(key, "/")
				extended, ok := master[path[0]]
				require.True(t, ok, key)
				for _, step := range path[1:] {
					index, err := strconv.ParseUint(
						step, 10, 31,
					)
					require.NoError(t, err)
					extended, err = extended.Derive(
						uint32(index),
					)
					require.NoError(t, err)
				}
				priv, err := extended.ECPrivKey()
				require.NoError(t, err)

				return priv
			}

			d, err := NewDescriptor(private)
			require.NoError(t, err)
			for mp := range uint32(d.MultipathLen()) {
				for _, idx := range []uint32{0, 7} {
					s := newCorpusSpend(
						t, d, mp, idx, privKey,
					)
					missingKeys := append(
						s.definiteKeys(), "",
					)
					require.Positive(t, s.spendAll(
						t, missingKeys, true, false,
					))
				}
			}
		})
	}
}

// TestSpendMiniscriptCorpus plans, signs and executes spends of every sane
// expression of the rust-miniscript corpora in each output type that takes a
// miniscript. The miniscript package runs the witnesses of the same corpora on
// its own, with missing keys and preimages as well; this covers what a plan
// adds to them: the scripts a spend reveals, and the sizes.
func TestSpendMiniscriptCorpus(t *testing.T) {
	t.Parallel()

	const (
		wshFile = "miniscript/testdata/props_from_rust.tsv"
		tapFile = "miniscript/testdata/props_from_rust_tap.tsv"
	)
	_, internal := btcec.PrivKeyFromBytes([]byte("internal"))
	internalKey := hex.EncodeToString(schnorr.SerializePubKey(internal))

	for _, tc := range []struct {
		name   string
		file   string
		ctx    miniscript.Context
		format string
	}{{
		name:   "wsh",
		file:   wshFile,
		ctx:    miniscript.P2WSH,
		format: "wsh(%s)",
	}, {
		name:   "sh-wsh",
		file:   wshFile,
		ctx:    miniscript.P2WSH,
		format: "sh(wsh(%s))",
	}, {
		name:   "sh",
		file:   wshFile,
		ctx:    miniscript.Legacy,
		format: "sh(%s)",
	}, {
		name:   "tr",
		file:   tapFile,
		ctx:    miniscript.P2TR,
		format: "tr(" + internalKey + ",%s)",
	}} {

		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Each letter of the corpus names a key, which the
			// lookups name by its serialization.
			var (
				keys     = make(map[string]string)
				privKeys = make(map[string]*btcec.PrivateKey)
			)
			for letter := 'A'; letter <= 'Z'; letter++ {
				priv, pub := btcec.PrivKeyFromBytes(
					[]byte(string(letter)),
				)
				key := pub.SerializeCompressed()
				if tc.ctx == miniscript.P2TR {
					key = schnorr.SerializePubKey(pub)
				}
				keys[string(letter)] = hex.EncodeToString(key)
				privKeys[hex.EncodeToString(key)] = priv
			}
			privKey := func(t *testing.T,
				key string) *btcec.PrivateKey {

				t.Helper()
				require.Contains(t, privKeys, key)

				return privKeys[key]
			}

			// The header of the file is not an expression.
			exprs := readCorpus(t, tc.file)[1:]

			var spent, spends atomic.Int64
			t.Cleanup(func() {
				t.Logf("spent %d of %d expressions in %d ways",
					spent.Load(), len(exprs), spends.Load())
				require.Positive(t, spent.Load())
			})

			spendExpr := func(t *testing.T, expr string) {
				_, err := miniscript.Parse(expr, tc.ctx)
				sane := err == nil

				desc := useKnownPreimage(expr)
				desc = corpusKey.ReplaceAllStringFunc(
					desc, func(s string) string {
						return keys[s]
					},
				)
				d, err := NewDescriptor(
					fmt.Sprintf(tc.format, desc),
				)
				if !sane {
					require.Error(t, err, expr)
					return
				}
				require.NoError(t, err, expr)

				n := newCorpusSpend(
					t, d, 0, 0, privKey,
				).spendAll(t, []string{""}, false)
				require.Positive(t, n, expr)
				spent.Add(1)
				spends.Add(int64(n))
			}

			for shard := range corpusShards {
				t.Run(strconv.Itoa(shard), func(t *testing.T) {
					t.Parallel()

					for i := shard; i < len(exprs); i +=
						corpusShards {

						spendExpr(t, exprs[i])
					}
				})
			}
		})
	}
}
