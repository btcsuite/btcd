// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/chainhash/v2"
)

// manifestVersion changes with the format of any file in the directory of a
// pipeline, and with the consensus rules, because a window that is saved as
// checked is not checked again.
const manifestVersion = 3

// manifestName is the name of the file with the manifest.
const manifestName = "manifest"

// manifest names everything that a pipeline needs to go on after a crash. All
// that it names is durable before the manifest is written, and is only deleted
// after another manifest has replaced it. See formal/tla/resume.
type manifest struct {
	Rules manifestRules

	// Tip is the last height of the chain, and Top the highest one that the
	// manifest says anything about. TopHash is its block.
	Tip, Top int32
	TopHash  chainhash.Hash

	// Salt is the salt of the deltas, and Deltas has their ranges in order.
	Salt   coindelta.Salt
	Deltas []coindelta.Range

	// Checked has the windows whose blocks have all passed their checks, in
	// order.
	Checked []int32

	// Logs has the logs of the other windows. Every match between two
	// blocks of the same delta is in them.
	Logs []savedLog

	// Txs has the number of transactions of each block that is part of a
	// delta or a checked window, and zero for the others.
	Txs []uint32

	// CoinBases has what coinBases needs to know of the blocks in Deltas.
	CoinBases []earlyCoinBase
}

// manifestRules is what the work of an earlier pipeline depends on, besides the
// blocks.
type manifestRules struct {
	Version     int
	Genesis     chainhash.Hash
	Window      int32
	SkipScripts bool

	// Base is the block that the pipeline goes on from, or the zero hash.
	Base chainhash.Hash

	// Trusted is the last block whose scripts are not checked, or the genesis
	// block. A window that was checked with another one may lack scripts.
	Trusted chainhash.Hash

	// trustedTo is the height of Trusted, and is not saved.
	trustedTo int32

	// Overwritten has the heights of the coinbases without outputs.
	Overwritten []int32
}

// trustedDepth is the number of blocks that must be above an assumed valid one. At
// the same difficulty they take two weeks, which is what Bitcoin Core asks for. So
// nobody can make a sync trust blocks that were made just for it.
//
// It is a variable for tests.
var trustedDepth int32 = 2016

// TrustedTo returns the height up to which a pipeline doesn't check scripts, which
// is that of the last checkpoint or of the assumed valid block. It is zero if all
// scripts are checked. SkipScripts isn't considered.
func TrustedTo(cfg *Config) int32 {
	trusted := cfg.Chain.CheckpointedTo()
	if cfg.AssumeValid != nil {
		height, err := cfg.Chain.HeaderHeightByHash(*cfg.AssumeValid)
		_, best := cfg.Chain.BestHeader()
		if err == nil && best-height >= trustedDepth {
			trusted = max(trusted, height)
		}
	}

	return min(trusted, cfg.Tip)
}

// savedLog says how much of a window's log was written completely.
type savedLog struct {
	Window int32
	Size   int64
}

func newRules(cfg *Config) (manifestRules, error) {
	height := TrustedTo(cfg)
	trusted, err := cfg.Chain.HeaderHashByHeight(height)
	if err != nil {
		return manifestRules{}, err
	}

	var base chainhash.Hash
	if cfg.Base != nil {
		base = cfg.Base.Hash()
	}

	return manifestRules{
		Base:        base,
		Version:     manifestVersion,
		Genesis:     *cfg.Chain.ChainParams().GenesisHash,
		Window:      cfg.Window,
		SkipScripts: cfg.SkipScripts,
		Trusted:     *trusted, trustedTo: height,
		Overwritten: cfg.Chain.OverwrittenCoinBases(cfg.Tip),
	}, nil
}

// joined returns whether a delta of the manifest has the block at a height.
func (m *manifest) joined(height int32) bool {
	i, found := slices.BinarySearchFunc(m.Deltas, height,
		func(r coindelta.Range, height int32) int {
			switch {
			case r.To <= height:
				return -1
			case r.From > height:
				return 1
			default:
				return 0
			}
		})

	return found && i < len(m.Deltas)
}

// checked returns a function that says whether the block at a height is in a
// checked window.
func (m *manifest) checked() func(height int32) bool {
	windows := make(map[int32]bool, len(m.Checked))
	for _, i := range m.Checked {
		windows[i] = true
	}

	return func(height int32) bool {
		return windows[(height-1)/m.Rules.Window]
	}
}

// released returns a function that says whether a pipeline which goes on from the
// manifest can do without the block at a height. That is so if the block is
// checked and part of a delta. An early coinbase may still have to be compared with
// that of a later block, until all blocks below bip34 are part of a delta.
func (m *manifest) released(bip34 int32) func(height int32) bool {
	checked := m.checked()
	allEarly := true
	for h := int32(1); h < min(bip34, m.Tip+1) && allEarly; h++ {
		allEarly = m.joined(h)
	}

	return func(height int32) bool {
		return checked(height) && m.joined(height) &&
			(allEarly || height < bip34)
	}
}

// usable returns why a pipeline with other rules, or for another chain, can't go
// on from the manifest. The function hashAt returns the hash of a block in the
// chain to validate.
func (m *manifest) usable(rules manifestRules, tip int32,
	hashAt func(int32) (*chainhash.Hash, error)) error {

	theirs := m.Rules
	switch {
	case theirs.Version != rules.Version:
		return fmt.Errorf("it has version %d, not %d", theirs.Version,
			rules.Version)

	case theirs.Genesis != rules.Genesis:
		return errors.New("it is for another network")

	case theirs.Base != rules.Base:
		return errors.New("it was made to go on from another block")

	case theirs.Window != rules.Window,
		theirs.SkipScripts != rules.SkipScripts,
		theirs.Trusted != rules.Trusted,
		!slices.Equal(theirs.Overwritten, rules.Overwritten):

		return errors.New("it was made with other settings")

	case m.Top > tip:
		return fmt.Errorf("it goes up to height %d, which is above %d",
			m.Top, tip)
	}
	if hash, err := hashAt(m.Top); err != nil {
		return err
	} else if *hash != m.TopHash {
		return fmt.Errorf("the chain has another block at height %d",
			m.Top)
	}

	// The checksum was right, so the rest can only be wrong because of a
	// mistake in this package.
	next := int32(0)
	for _, r := range m.Deltas {
		if r.From < next || r.To <= r.From || r.To > m.Top+1 {
			return fmt.Errorf("%w: bad range %v", ErrCorrupt, r)
		}
		next = r.To
	}
	if len(m.Txs) != int(m.Top)+1 {
		return fmt.Errorf("%w: %d heights up to %d", ErrCorrupt,
			len(m.Txs), m.Top)
	}
	for _, w := range m.Checked {
		// The last window may end before its full size, so only its
		// start is known to be below the newest block.
		if w < 0 || int64(w)*int64(theirs.Window) >= int64(m.Top) {
			return fmt.Errorf("%w: bad window %d", ErrCorrupt, w)
		}
	}

	return nil
}

// encode serializes a manifest, with a checksum at the end.
func (m *manifest) encode() ([]byte, error) {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(m); err != nil {
		return nil, err
	}

	return binary.LittleEndian.AppendUint32(
		buf.Bytes(), crc32.Checksum(buf.Bytes(), castagnoli),
	), nil
}

func decodeManifest(raw []byte) (*manifest, error) {
	end := len(raw) - 4
	if end < 0 || crc32.Checksum(raw[:end], castagnoli) !=
		binary.LittleEndian.Uint32(raw[end:]) {

		return nil, fmt.Errorf("%w: bad manifest", ErrCorrupt)
	}
	m := new(manifest)
	if err := gob.NewDecoder(bytes.NewReader(raw[:end])).Decode(m); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
	}

	return m, nil
}

// readManifest returns the manifest in a directory, or nil if there is none.
func readManifest(dir string) (*manifest, error) {
	raw, err := os.ReadFile(filepath.Join(dir, manifestName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	return decodeManifest(raw)
}

// write replaces the manifest in a directory. After a crash there is either the
// old one or the new one, and once this returns it is the new one.
func (m *manifest) write(dir string) error {
	raw, err := m.encode()
	if err != nil {
		return err
	}
	path := filepath.Join(dir, manifestName)
	f, err := os.Create(path + ".tmp")
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}

	return syncDir(dir)
}

// syncDir makes new, renamed and deleted files of a directory durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}

	return errors.Join(d.Sync(), d.Close())
}

// SavedTip returns the tip of the pipeline whose state is in a directory, and
// whether all of its blocks were joined already. The latter means that a
// pipeline with the same tip has little left to do. If there is no state, the
// height is zero.
func SavedTip(dir string) (tip int32, joined bool) {
	m, err := readManifest(dir)
	if err != nil || m == nil {
		return 0, false
	}

	return m.Tip, slices.Equal(m.Deltas, []coindelta.Range{{To: m.Tip + 1}})
}
