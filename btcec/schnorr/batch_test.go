package schnorr

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
)

func makeBatch(t testing.TB, rng *rand.Rand, n int) []BatchItem {
	items := make([]BatchItem, n)
	for i := range items {
		var kb [32]byte
		rng.Read(kb[:])
		key, _ := btcec.PrivKeyFromBytes(kb[:])
		hash := make([]byte, 32)
		rng.Read(hash)
		sig, err := Sign(key, hash)
		if err != nil {
			t.Fatal(err)
		}
		items[i] = BatchItem{Sig: sig, Hash: hash, PubKey: key.PubKey()}
	}
	return items
}

func TestBatchVerify(t *testing.T) {
	rng := rand.New(rand.NewSource(14))
	for _, n := range []int{0, 1, 7, 8, 9, 33, 200} {
		items := makeBatch(t, rng, n)
		if !BatchVerify(items) {
			t.Fatalf("n=%d: valid batch rejected", n)
		}
		if n == 0 {
			continue
		}
		// Break one item in several ways; the batch must fail and
		// BatchVerifyEach must point at exactly that item.
		for trial := 0; trial < 4; trial++ {
			bad := rng.Intn(n)
			orig := items[bad]
			switch trial {
			case 0:
				h := append([]byte(nil), orig.Hash...)
				h[0] ^= 1
				items[bad].Hash = h
			case 1:
				other, _ := btcec.NewPrivateKey()
				items[bad].PubKey = other.PubKey()
			case 2:
				raw := orig.Sig.Serialize()
				raw[40] ^= 0x10
				s, err := ParseSignature(raw)
				if err != nil {
					continue
				}
				items[bad].Sig = s
			case 3:
				// Swap two signatures' hashes (both become invalid
				// unless n == 1).
				if n < 2 {
					continue
				}
				o := (bad + 1) % n
				items[bad].Hash, items[o].Hash = items[o].Hash,
					items[bad].Hash
			}
			if BatchVerify(items) {
				t.Fatalf("n=%d trial %d: invalid batch accepted", n,
					trial)
			}
			res := make([]bool, n)
			if BatchVerifyEach(items, res) {
				t.Fatal("BatchVerifyEach reported all valid")
			}
			for i := range items {
				want := items[i].Sig.Verify(items[i].Hash,
					items[i].PubKey)
				if res[i] != want {
					t.Fatalf("result %d = %v, want %v", i, res[i],
						want)
				}
			}
			if trial == 3 {
				o := (bad + 1) % n
				items[bad].Hash, items[o].Hash = items[o].Hash,
					items[bad].Hash
			}
			items[bad] = orig
		}
	}
}

// TestBatchOddKey checks keys with odd y, which BIP-340 treats as their
// even-y counterparts.
func TestBatchOddKey(t *testing.T) {
	rng := rand.New(rand.NewSource(15))
	items := makeBatch(t, rng, 20)
	for i := range items {
		var j btcec.JacobianPoint
		items[i].PubKey.AsJacobian(&j)
		j.Y.Negate(1).Normalize()
		items[i].PubKey = btcec.NewPublicKey(&j.X, &j.Y)
	}
	if !BatchVerify(items) {
		t.Fatal("odd-y keys rejected")
	}
}

func BenchmarkBatchVerify(b *testing.B) {
	rng := rand.New(rand.NewSource(16))
	for _, n := range []int{16, 64, 256, 1024, 4096} {
		items := makeBatch(b, rng, n)
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if !BatchVerify(items) {
					b.Fatal("rejected")
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/
				float64(b.N)/float64(n), "ns/sig")
		})
	}
}
