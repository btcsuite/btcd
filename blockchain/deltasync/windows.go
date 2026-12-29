// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/wire/v2"
)

// matchHeader is the size of a match in a window's log, without the script.
const matchHeader = 4 + 4 + 4 + 4 + 8 + 4

// flushAt is the size at which the buffer of a window goes to its file.
const flushAt = 32 << 10

// chunkHeader is the size of what precedes each piece of a log.
const chunkHeader = 4 + 4

// windows collects the coins that each block spends. Matches come out of the
// merges in no useful order, while the checks of a block need all of its coins
// at once. So matches are partitioned by the height of the spender into windows
// of consecutive heights, each with a file of its own. A window is complete
// when all of its blocks are known and all of their inputs were matched.
//
// A log only grows, until it is dropped. So the sizes that sync returns stay
// good for going on after a crash, whatever is written later. The matches that
// come after that are reported again, by blocks or deltas that are not in the
// checkpoint, which leaves copies in the log.
type windows struct {
	dir      string
	from, to int32
	size     int32
	all      []window

	// logged is the size of all logs on disk.
	logged atomic.Int64

	// complete is called once for each window.
	complete func(i int)
}

type window struct {
	// open counts the blocks that are not known yet, plus the inputs of the
	// known blocks that have not been matched.
	open atomic.Int64

	// unchecked counts the blocks that have not passed all checks.
	unchecked atomic.Int32

	// restored is whether an earlier pipeline has checked the window. It
	// needs no coins then.
	restored bool

	// logged is that of windows.
	logged *atomic.Int64

	// The log is what is in the file, up to size, and then buf, which starts
	// with room for a header unless it is empty. If dirty is set, the file has
	// to be synced.
	mu    sync.Mutex
	buf   []byte
	f     *os.File
	size  int64
	dirty bool
}

func newWindows(dir string, from, to, size int32,
	complete func(int)) *windows {

	w := &windows{dir: dir, from: from, to: to, size: size,
		complete: complete}
	w.all = make([]window, (to-from+size-1)/size)
	for i := range w.all {
		lo, hi := w.bounds(i)
		w.all[i].logged = &w.logged
		w.all[i].open.Store(int64(hi - lo))
		w.all[i].unchecked.Store(hi - lo)
	}

	return w
}

// restore goes on from the windows of an earlier pipeline. The function known
// returns whether a block is part of a delta that is there from the start, and
// open has the number of spends in these deltas for each window.
//
// It returns the windows that are complete, for which complete is not called.
func (w *windows) restore(m *manifest, known func(int32) bool,
	open []int64) ([]int, error) {

	for _, i := range m.Checked {
		w.all[i].restored = true
		w.all[i].unchecked.Store(0)
	}
	for _, log := range m.Logs {
		if int(log.Window) >= len(w.all) {
			// The tip was higher then.
			continue
		}
		if log.Window < 0 || w.all[log.Window].restored {

			return nil, fmt.Errorf("%w: log of window %d",
				ErrCorrupt, log.Window)
		}
		err := w.all[log.Window].reopen(
			w.path(int(log.Window)), log.Size,
		)
		if err != nil {
			return nil, err
		}
	}

	var done []int
	for i := range w.all {
		win := &w.all[i]
		if win.restored {
			continue
		}
		left := open[i]
		lo, hi := w.bounds(i)
		for h := lo; h < hi; h++ {
			if !known(h) {
				left++
			}
		}
		win.open.Store(left)
		if left == 0 {
			done = append(done, i)
		}
	}

	return done, nil
}

// reopen opens the log of an earlier pipeline and drops what comes after size.
func (w *window) reopen(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	if err != nil {
		return err
	}
	w.f = f
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() < size {
		return fmt.Errorf("%w: %s has %d bytes, not %d", ErrCorrupt,
			path, info.Size(), size)
	}
	w.size = size
	w.logged.Add(size)

	return f.Truncate(size)
}

// allMatched returns whether all inputs of all windows that this pipeline has to
// check have a coin.
func (w *windows) allMatched() bool {
	for i := range w.all {
		if !w.all[i].restored && w.all[i].open.Load() != 0 {
			return false
		}
	}

	return true
}

// bounds returns the first height of a window and the one after its last.
func (w *windows) bounds(i int) (int32, int32) {
	lo := w.from + int32(i)*w.size
	return lo, min(lo+w.size, w.to)
}

// addBlock says how many inputs a block has. It must be called before the
// block's inputs can match.
func (w *windows) addBlock(height int32, inputs int) {
	w.settle(w.index(height), int64(inputs)-1)
}

// index returns the window of a height.
func (w *windows) index(height int32) int { return int((height - w.from) / w.size) }

func (w *windows) settle(i int, change int64) {
	if !w.all[i].restored && w.all[i].open.Add(change) == 0 {
		w.complete(i)
	}
}

// match is the coindelta.Matcher. The matches of a merge are mostly for one or two
// windows, so each window is only locked once for all of its matches.
func (w *windows) match(matches []coindelta.Match) error {
	byHeight := func(a, b coindelta.Match) int {
		return cmp.Compare(a.Spender.Height, b.Spender.Height)
	}
	lo := slices.MinFunc(matches, byHeight).Spender.Height
	hi := slices.MaxFunc(matches, byHeight).Spender.Height
	if w.index(lo) != w.index(hi) {
		slices.SortFunc(matches, byHeight)
	}

	buf := encodings.Get().(*[]byte)
	defer encodings.Put(buf)
	for len(matches) > 0 {
		i, n := w.index(matches[0].Spender.Height), len(matches)
		if i != w.index(hi) {
			n = slices.IndexFunc(matches, func(m coindelta.Match) bool {
				return w.index(m.Spender.Height) != i
			})
		}
		if win := &w.all[i]; !win.restored {
			*buf = encodeMatches((*buf)[:0], matches[:n])
			if err := win.append(*buf, w, i); err != nil {
				return err
			}
		}
		w.settle(i, -int64(n))
		matches = matches[n:]
	}

	return nil
}

// encodings holds buffers for encodeMatches.
var encodings = sync.Pool{New: func() any { return new([]byte) }}

// encodeMatches appends matches in the format of the logs. That includes the coins that
// are spent in their own block. Otherwise the checks would have to compute the ID of every
// transaction to find these.
func encodeMatches(b []byte, matches []coindelta.Match) []byte {
	le := binary.LittleEndian
	for i := range matches {
		m := &matches[i]
		code := uint32(m.Coin.Height) << 1
		if m.Coin.CoinBase {
			code |= 1
		}
		b = le.AppendUint32(b, uint32(m.Spender.Height))
		b = le.AppendUint32(b, m.Spender.Tx)
		b = le.AppendUint32(b, m.Spender.Input)
		b = le.AppendUint32(b, code)
		b = le.AppendUint64(b, uint64(m.Coin.Value))
		b = le.AppendUint32(b, uint32(len(m.Coin.PkScript)))
		b = append(b, m.Coin.PkScript...)
	}

	return b
}

func (w *windows) path(i int) string {
	return filepath.Join(w.dir, fmt.Sprintf("%06d.coins", i))
}

// append adds encoded matches to the log of window i.
func (w *window) append(encoded []byte, all *windows, i int) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if len(w.buf) == 0 {
		w.buf = append(w.buf, make([]byte, chunkHeader)...)
	}
	w.buf = append(w.buf, encoded...)
	if len(w.buf) < flushAt {
		return nil
	}

	return w.flush(all.path(i))
}

// flush writes the buffer to the file. It is one chunk, which starts with its
// size and checksum. The caller holds mu.
func (w *window) flush(path string) error {
	if len(w.buf) == 0 {
		return nil
	}
	if w.f == nil {
		// A file that an earlier pipeline has left is of no use.
		f, err := os.OpenFile(
			path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600,
		)
		if err != nil {
			return err
		}
		w.f = f
	}
	matches := w.buf[chunkHeader:]
	binary.LittleEndian.PutUint32(w.buf, uint32(len(matches)))
	binary.LittleEndian.PutUint32(
		w.buf[4:], crc32.Checksum(matches, castagnoli),
	)
	if _, err := w.f.WriteAt(w.buf, w.size); err != nil {
		return err
	}
	w.size += int64(len(w.buf))
	w.logged.Add(int64(len(w.buf)))
	w.buf = w.buf[:0]
	w.dirty = true

	return nil
}

// read returns the whole log without the headers of the chunks.
func (w *window) read() ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	buf := w.buf[min(chunkHeader, len(w.buf)):]
	if w.f == nil {
		return slices.Clone(buf), nil
	}
	file := make([]byte, w.size, w.size+int64(len(buf)))
	if _, err := w.f.ReadAt(file, 0); err != nil {
		return nil, err
	}

	// Moving the chunks together needs no second buffer.
	log := file[:0]
	for len(file) > 0 {
		if len(file) < chunkHeader {
			return nil, ErrCorrupt
		}
		size := int(binary.LittleEndian.Uint32(file))
		sum := binary.LittleEndian.Uint32(file[4:])
		file = file[chunkHeader:]
		if size > len(file) ||
			crc32.Checksum(file[:size], castagnoli) != sum {

			return nil, fmt.Errorf("%w: %s", ErrCorrupt, w.f.Name())
		}
		log = append(log, file[:size]...)
		file = file[size:]
	}

	return append(log, buf...), nil
}

// blockCoins has the coins that one block spends, in the format of the logs. They are in
// no particular order, and there may be copies.
type blockCoins struct {
	log []byte

	// at has the offsets of the coins in the log.
	at []uint32
}

// take returns the coins of a complete window for each of its blocks.
func (w *windows) take(i int) ([]blockCoins, error) {
	log, err := w.all[i].read()
	if err != nil {
		return nil, err
	}
	if uint64(len(log)) > math.MaxUint32 {
		return nil, fmt.Errorf("the coins of window %d take up %d bytes",
			i, len(log))
	}

	// Count first, so that all offsets fit into one allocation.
	lo, hi := w.bounds(i)
	counts, total := make([]int, hi-lo), 0
	for rest := log; len(rest) > 0; total++ {
		if len(rest) < matchHeader {
			return nil, ErrCorrupt
		}
		height := int32(binary.LittleEndian.Uint32(rest))
		size := uint64(binary.LittleEndian.Uint32(rest[24:]))
		if uint64(len(rest)-matchHeader) < size || height < lo ||
			height >= hi {

			return nil, ErrCorrupt
		}
		counts[height-lo]++
		rest = rest[matchHeader+int(size):]
	}
	all, blocks := make([]uint32, total), make([]blockCoins, hi-lo)
	for j, n := range counts {
		blocks[j], all = blockCoins{log, all[:0:n]}, all[n:]
	}
	for at := 0; at < len(log); {
		m := log[at:]
		block := &blocks[int32(binary.LittleEndian.Uint32(m))-lo]
		block.at = append(block.at, uint32(at))
		at += matchHeader + int(binary.LittleEndian.Uint32(m[24:]))
	}

	return blocks, nil
}

// order returns the coins of a block in the order of the inputs that spend them. The
// first transaction has no coins. The error is ErrCorrupt unless every input has one.
func (c *blockCoins) order(txs []*wire.MsgTx) ([]blockchain.SpentTxOut, error) {
	// Find out where the coins of each transaction start.
	first, total := make([]uint32, len(txs)), 0
	for i, tx := range txs {
		first[i] = uint32(total)
		if i > 0 {
			total += len(tx.TxIn)
		}
	}
	coins, found := make([]blockchain.SpentTxOut, total), 0
	for _, at := range c.at {
		m := c.log[at:]
		u32 := func(off int) uint32 {
			return binary.LittleEndian.Uint32(m[off:])
		}
		tx, input := u32(4), u32(8)
		if tx == 0 || uint64(tx) >= uint64(len(txs)) ||
			uint64(input) >= uint64(len(txs[tx].TxIn)) {

			return nil, fmt.Errorf("%w: coin for input %d of "+
				"transaction %d", ErrCorrupt, input, tx)
		}
		end := matchHeader + int(u32(24))
		coin := blockchain.SpentTxOut{
			Amount:     int64(binary.LittleEndian.Uint64(m[16:])),
			PkScript:   m[matchHeader:end:end],
			Height:     int32(u32(12) >> 1),
			IsCoinBase: u32(12)&1 == 1,
		}

		// The script of a coin is not nil, even if it is empty.
		to := &coins[first[tx]+input]
		if to.PkScript == nil {
			*to = coin
			found++
			continue
		}

		// The matches of an earlier pipeline may have been reported again.
		// On a valid chain the copies are equal, and if they aren't, the
		// pipeline must not depend on which one it gets.
		if to.Height != coin.Height || to.IsCoinBase != coin.IsCoinBase ||
			to.Amount != coin.Amount ||
			!bytes.Equal(to.PkScript, coin.PkScript) {

			return nil, fmt.Errorf("%w: two coins for input %d of "+
				"transaction %d", ErrCorrupt, input, tx)
		}
	}
	if found < total {
		return nil, fmt.Errorf("%w: %d inputs have %d coins", ErrCorrupt,
			total, found)
	}

	return coins, nil
}

// blockChecked says that a block has passed all checks. It returns whether it was
// the last one of its window, whose log can be dropped then.
func (w *windows) blockChecked(height int32) (window int, last bool) {
	i := w.index(height)
	return i, w.all[i].unchecked.Add(-1) == 0
}

// checked returns the windows whose blocks have all passed their checks. One
// that the tip cuts off is left out, since it may get more blocks later.
func (w *windows) checked() []int32 {
	var checked []int32
	for i := range w.all {
		lo, hi := w.bounds(i)
		if hi-lo == w.size && w.all[i].unchecked.Load() == 0 {
			checked = append(checked, int32(i))
		}
	}

	return checked
}

// sync makes the logs durable, except for those of the windows in skip, which is
// sorted. It returns their sizes.
func (w *windows) sync(skip []int32) ([]savedLog, error) {
	var (
		logs  []savedLog
		dirty []*os.File
	)
	for i := range w.all {
		if _, found := slices.BinarySearch(skip, int32(i)); found {
			continue
		}
		win := &w.all[i]
		win.mu.Lock()
		err := win.flush(w.path(i))
		if win.dirty {
			dirty = append(dirty, win.f)
			win.dirty = false
		}
		size := win.size
		win.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if size > 0 {
			logs = append(logs, savedLog{int32(i), size})
		}
	}

	// Waiting for one file after the other would take long, and disks can do
	// many at once.
	var (
		wg   sync.WaitGroup
		next atomic.Int64
		errs = make([]error, 16)
	)
	for i := range errs {
		wg.Go(func() {
			for errs[i] == nil {
				j := int(next.Add(1) - 1)
				if j >= len(dirty) {
					return
				}
				errs[i] = dirty[j].Sync()
			}
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return logs, syncDir(w.dir)
}

// drop deletes the log of a window that is checked.
func (w *windows) drop(i int) error {
	win := &w.all[i]
	win.mu.Lock()
	defer win.mu.Unlock()

	w.logged.Add(-win.size)
	win.buf, win.size, win.dirty = nil, 0, false
	if win.f == nil {
		return nil
	}
	err := errors.Join(win.f.Close(), os.Remove(w.path(i)))
	win.f = nil

	return err
}

// close closes the logs and leaves them where they are.
func (w *windows) close() {
	for i := range w.all {
		win := &w.all[i]
		win.mu.Lock()
		if win.f != nil {
			_ = win.f.Close()
			win.f = nil
		}
		win.buf = nil
		win.mu.Unlock()
	}
}
