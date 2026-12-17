package shrincs

import (
	"crypto/sha256"
	"encoding/binary"
)

// laneCount is the number of compressions that run side by side.
const laneCount = 4

// Offsets into the part of a block that each lane has to itself. An address
// is 22 bytes, so its last six bytes land here: the low half of the second
// payload word and the whole third one. The message follows.
const (
	laneHeadSize = 16
	laneTailSize = sha256.BlockSize - laneHeadSize
	laneStep     = addressSize - 4 - laneHeadSize
	laneMsg      = addressSize - laneHeadSize
)

// lanes holds up to laneCount inputs of F, H or PRF, and their outputs. Each
// input is the single block that follows the pk_seed block, padding included.
// The blocks share their first 16 bytes, which hold the address up to the
// high half of its second payload word. That covers all chains of a one-time
// key and all nodes of a FORS key, whose second payload word, a chain index
// or a height, is always below 2^16.
type lanes struct {
	head [laneHeadSize]byte
	tail [laneCount][laneTailSize]byte
	out  [laneCount]node
}

// setPrefix sets the part of the address that all lanes share. The low half
// of the second payload word and the third word are given per lane.
func (l *lanes) setPrefix(adrs *address) {
	copy(l.head[:], adrs[:laneHeadSize])
}

// set makes tweak(adrs, left || right) the input of lane i, where adrs is the
// shared prefix completed by word2 and word3. A nil right stands for a message
// of one node.
func (l *lanes) set(i int, word2 uint16, word3 uint32, left, right *node) {
	tail := &l.tail[i]
	*tail = [laneTailSize]byte{}

	binary.BigEndian.PutUint16(tail[:], word2)
	binary.BigEndian.PutUint32(tail[laneStep:], word3)
	copy(tail[laneMsg:], left[:])
	end := laneMsg + n
	if right != nil {
		copy(tail[end:], right[:])
		end += n
	}

	// The bit length counts the pk_seed block and the shared bytes.
	tail[end] = 0x80
	binary.BigEndian.PutUint64(
		tail[laneTailSize-8:],
		uint64(sha256.BlockSize+laneHeadSize+end)*8,
	)
}

// compress evaluates the first count lanes of t.lanes. The outputs of the
// other lanes are unspecified.
func (t *hasher) compress(count int) {
	l := &t.lanes
	if haveCompress4 {
		compress4(&t.chaining, l)
		return
	}

	copy(t.buf[:], l.head[:])
	for i := range count {
		copy(t.buf[laneHeadSize:], l.tail[i][:])

		// This is the body of finish, repeated for the reason given
		// there.
		if err := t.restore.UnmarshalBinary(t.midstate[:]); err != nil {
			panic(err)
		}
		t.w.Write(t.buf[:sha256.BlockSize])
		state, _ := t.save.AppendBinary(t.state[:0])
		copy(l.out[i][:], state[len(sha256Magic):])
	}
}

// chains advances each chain value in x, which holds one node per entry of
// from, from step from[i] to step to[i]. Every chain is at most
// 1<<wotsTWChainBits - 1 steps long. The address is that of chain 0 at step 0.
//
// The chains differ in length, so they are started longest first and a lane
// that finishes one takes the next. The lanes then run dry at nearly the same
// time.
func (t *hasher) chains(adrs *address, x []byte, from, to []uint32) {
	// Sort the chains by length into one linked list per length. Links are
	// chain indexes plus one, so that zero ends a list.
	var (
		first [1 << wotsTWChainBits]uint8
		next  [wotsTWChainCount + 1]uint8
		order [wotsTWChainCount]uint8
	)
	for i := range from {
		steps := to[i] - from[i]
		next[i+1] = first[steps]
		first[steps] = uint8(i + 1)
	}
	todo := order[:0]
	for steps := len(first) - 1; steps > 0; steps-- {
		for c := first[steps]; c != 0; c = next[c] {
			todo = append(todo, c-1)
		}
	}

	type lane struct {
		chain      uint8
		step, stop uint32
	}
	var (
		l       = &t.lanes
		running [laneCount]lane
		active  int
	)
	start := func(i int) {
		c := todo[0]
		todo = todo[1:]
		running[i] = lane{chain: c, step: from[c], stop: to[c]}
		l.set(i, uint16(c), from[c], (*node)(x[int(c)*n:]), nil)
	}

	l.setPrefix(adrs)
	for active < laneCount && len(todo) > 0 {
		start(active)
		active++
	}

	for active > 0 {
		t.compress(active)

		for i := 0; i < active; {
			r := &running[i]
			r.step++
			if r.step < r.stop {
				binary.BigEndian.PutUint32(
					l.tail[i][laneStep:], r.step,
				)
				copy(l.tail[i][laneMsg:], l.out[i][:])
				i++

				continue
			}

			copy(x[int(r.chain)*n:], l.out[i][:])
			if len(todo) > 0 {
				start(i)
				i++

				continue
			}

			// No chain is left to start, so move the last lane
			// here and look at this slot again.
			active--
			running[i] = running[active]
			l.tail[i] = l.tail[active]
			l.out[i] = l.out[active]
		}
	}
}

// chainSecrets derives the secret start of each chain in x, which holds a
// whole number of nodes, from skSeed. The address is that of chain 0.
func (t *hasher) chainSecrets(adrs *address, skSeed *node, x []byte) {
	l := &t.lanes
	l.setPrefix(adrs)
	for base := 0; base < len(x)/n; base += laneCount {
		count := min(laneCount, len(x)/n-base)
		for i := range count {
			l.set(i, uint16(base+i), 0, skSeed, nil)
		}
		t.compress(count)
		for i := range count {
			copy(x[(base+i)*n:], l.out[i][:])
		}
	}
}
