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
