package gcs

import (
	"math/bits"
	"math/rand/v2"
	"testing"

	"github.com/aead/siphash"
)

// TestHashMatchAnyLargeFilter checks that HashMatchAny agrees with
// ZipMatchAny when N*M exceeds 2^32. With the BIP158 parameters this is the
// case for every filter with more than 5,471 elements.
func TestHashMatchAnyLargeFilter(t *testing.T) {
	const (
		P = 19
		M = 784931
		N = 7715
	)

	rng := rand.New(rand.NewChaCha8([32]byte{'g', 'c', 's'}))
	randItem := func() []byte {
		b := make([]byte, 32)
		for i := range b {
			b[i] = byte(rng.Uint32())
		}
		return b
	}

	var key [KeySize]byte
	for i := range key {
		key[i] = byte(rng.Uint32())
	}
	elems := make([][]byte, N)
	for i := range elems {
		elems[i] = randItem()
	}
	f, err := BuildGCSFilter(P, M, key, elems)
	if err != nil {
		t.Fatalf("unable to build filter: %v", err)
	}
	nm := uint64(f.N()) * M
	if nm <= 1<<32 {
		t.Fatalf("N*M = %d does not exceed 2^32", nm)
	}

	reduce := func(d []byte) uint64 {
		hi, _ := bits.Mul64(siphash.Sum64(d, &key), nm)
		return hi
	}
	full := make(map[uint64]struct{}, N)
	low := make(map[uint32]struct{}, N)
	for _, e := range elems {
		v := reduce(e)
		full[v] = struct{}{}
		low[uint32(v)] = struct{}{}
	}

	// Find an item that is not in the filter but whose value shares its low
	// 32 bits with a filter value.
	var item []byte
	for i := 0; item == nil; i++ {
		if i == 50_000_000 {
			t.Fatal("no colliding item found")
		}
		q := randItem()
		v := reduce(q)
		_, inFull := full[v]
		_, inLow := low[uint32(v)]
		if !inFull && inLow {
			item = q
		}
	}

	query := [][]byte{item}
	zip, err := f.ZipMatchAny(key, query)
	if err != nil {
		t.Fatalf("ZipMatchAny: %v", err)
	}
	hash, err := f.HashMatchAny(key, query)
	if err != nil {
		t.Fatalf("HashMatchAny: %v", err)
	}
	if zip {
		t.Fatal("ZipMatchAny matched an item that is not in the filter")
	}
	if hash != zip {
		t.Fatalf("HashMatchAny = %v, ZipMatchAny = %v", hash, zip)
	}
}
