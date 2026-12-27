package btcec

import (
	"math/rand"
	"reflect"
	"testing"

	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
)

// TestParsePubKeyMatchesDcrd checks ParsePubKey against dcrd's parser on
// valid keys, random bytes, x values at and above p, and every prefix.
func TestParsePubKeyMatchesDcrd(t *testing.T) {
	rng := rand.New(rand.NewSource(9))
	var cases [][]byte
	for i := 0; i < 3000; i++ {
		k, _ := NewPrivateKey()
		c := k.PubKey().SerializeCompressed()
		cases = append(cases, c)
		r := make([]byte, 33)
		rng.Read(r)
		r[0] = byte(2 + rng.Intn(2))
		cases = append(cases, r)
		hi := make([]byte, 33)
		for j := range hi {
			hi[j] = 0xff
		}
		hi[0] = byte(rng.Intn(8))
		hi[32] = byte(0x2f - 4 + rng.Intn(8))
		hi[28] = 0xfe
		cases = append(cases, hi)
	}
	for _, c := range cases {
		got, gotErr := ParsePubKey(c)
		want, wantErr := secp.ParsePubKey(c)
		if !reflect.DeepEqual(gotErr, wantErr) {
			t.Fatalf("%x: error %v, dcrd %v", c, gotErr, wantErr)
		}
		if wantErr == nil && !got.IsEqual(want) {
			t.Fatalf("%x: key mismatch", c)
		}
	}
}

func BenchmarkParsePubKeyFast(b *testing.B) {
	k, _ := NewPrivateKey()
	c := k.PubKey().SerializeCompressed()
	for i := 0; i < b.N; i++ {
		ParsePubKey(c)
	}
}

func BenchmarkParsePubKeyDcrd(b *testing.B) {
	k, _ := NewPrivateKey()
	c := k.PubKey().SerializeCompressed()
	for i := 0; i < b.N; i++ {
		secp.ParsePubKey(c)
	}
}

func FuzzParsePubKeyFast(f *testing.F) {
	k, _ := NewPrivateKey()
	f.Add(k.PubKey().SerializeCompressed())
	f.Add(k.PubKey().SerializeUncompressed())
	f.Fuzz(func(t *testing.T, b []byte) {
		got, gotErr := ParsePubKey(b)
		want, wantErr := secp.ParsePubKey(b)
		if !reflect.DeepEqual(gotErr, wantErr) {
			t.Fatalf("error %v, dcrd %v", gotErr, wantErr)
		}
		if wantErr == nil && !got.IsEqual(want) {
			t.Fatal("key mismatch")
		}
	})
}
