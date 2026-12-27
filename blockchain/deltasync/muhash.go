// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"crypto/sha256"
	"encoding/binary"
	"math/big"
	"slices"

	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"golang.org/x/crypto/chacha20"
)

// muHashSize is the size of a MuHash state in bytes.
const muHashSize = 384

// The modulus is the prime 2^3072 - muHashC.
const muHashC = 1103717

var (
	muHashPrime = new(big.Int).Sub(
		new(big.Int).Lsh(big.NewInt(1), 8*muHashSize),
		big.NewInt(muHashC),
	)
	muHashMask = new(big.Int).Sub(
		new(big.Int).Lsh(big.NewInt(1), 8*muHashSize), big.NewInt(1),
	)
	muHashCInt = big.NewInt(muHashC)
)

// MuHash is a hash of a set of coins that doesn't depend on their order. It is
// the one that Bitcoin Core reports as "muhash" in gettxoutsetinfo, which makes
// it possible to compare two UTXO sets without copying one of them. The product
// of two hashes is the hash of the union, so shards can be hashed at once.
type MuHash struct {
	product *big.Int

	// These are kept only to save allocations.
	factor, wide, high big.Int
	serialized         []byte
}

// NewMuHash returns the hash of the empty set.
func NewMuHash() *MuHash { return &MuHash{product: big.NewInt(1)} }

// Add adds a coin.
func (m *MuHash) Add(op wire.OutPoint, coin *coindelta.Coin) {
	code := uint32(coin.Height) << 1
	if coin.CoinBase {
		code |= 1
	}
	b := append(m.serialized[:0], op.Hash[:]...)
	b = binary.LittleEndian.AppendUint32(b, op.Index)
	b = binary.LittleEndian.AppendUint32(b, code)
	b = binary.LittleEndian.AppendUint64(b, uint64(coin.Value))
	switch n := len(coin.PkScript); {
	case n < 0xfd:
		b = append(b, byte(n))
	case n <= 0xffff:
		b = append(b, 0xfd)
		b = binary.LittleEndian.AppendUint16(b, uint16(n))
	default:
		b = append(b, 0xfe)
		b = binary.LittleEndian.AppendUint32(b, uint32(n))
	}
	b = append(b, coin.PkScript...)
	m.serialized = b
	m.insert(b)
}

// insert adds an element of any kind.
func (m *MuHash) insert(data []byte) {
	key := sha256.Sum256(data)
	var nonce [chacha20.NonceSize]byte
	stream, err := chacha20.NewUnauthenticatedCipher(key[:], nonce[:])
	if err != nil {
		// The sizes of the key and the nonce are constant.
		panic(err)
	}
	var num [muHashSize]byte
	stream.XORKeyStream(num[:], num[:])
	slices.Reverse(num[:])
	m.multiply(m.factor.SetBytes(num[:]))
}

// Combine adds all the coins of another hash.
func (m *MuHash) Combine(o *MuHash) { m.multiply(o.product) }

// multiply reduces with 2^3072 = c mod p, which is much faster than a division.
func (m *MuHash) multiply(x *big.Int) {
	m.wide.Mul(m.product, x)
	for m.wide.BitLen() > 8*muHashSize {
		m.high.Rsh(&m.wide, 8*muHashSize)
		m.wide.And(&m.wide, muHashMask)
		m.high.Mul(&m.high, muHashCInt)
		m.wide.Add(&m.wide, &m.high)
	}
	m.product.Set(&m.wide)
}

// Sum returns the hash, which prints like the one of Bitcoin Core.
func (m *MuHash) Sum() chainhash.Hash {
	reduced := new(big.Int).Mod(m.product, muHashPrime)
	var num [muHashSize]byte
	reduced.FillBytes(num[:])
	slices.Reverse(num[:])

	return sha256.Sum256(num[:])
}
