package shrincs

import (
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// The keygen vectors and signature inputs come from SHRINCS/shrincs-bip
// at d1c8fdcb6afe and testdata/gen/gen_extra.py. We refreshed the
// signatures with SHRINCS/bips at 19e39029 using testdata/gen/refresh.py.
// These SHA-256 fingerprints pin the local CSV files.
const (
	keygenVectorsFingerprint = "bb95274a3fdcca72c7743fe0f4336827e62bab92f8" +
		"a048320edacfc0548f672a"

	signatureVectorsFingerprint = "7db1e21015b7bba6b8b70dc9e547038472ef9c" +
		"86644086ffaf93d5c8154cd279"

	// extraVectorsFingerprint guards testdata/reference_extra.csv, which
	// is generated here rather than taken from the BIP repository.
	extraVectorsFingerprint = "46279fb64ab2c3cafc990f6baa97cdd3ca16065565" +
		"8ca6d70effb76ebb904d76"
)

// readVectors checks the fingerprint of a CSV file in testdata and returns
// its rows keyed by column name.
func readVectors(t *testing.T, name, fingerprint string) []map[string]string {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}

	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != fingerprint {
		t.Fatalf("%s fingerprint %s, want %s", name, got, fingerprint)
	}

	records, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	if len(records) < 2 {
		t.Fatalf("%s has no vectors", name)
	}

	header := records[0]
	rows := make([]map[string]string, 0, len(records)-1)
	for _, rec := range records[1:] {
		row := make(map[string]string, len(header))
		for i, col := range header {
			row[col] = rec[i]
		}
		rows = append(rows, row)
	}

	return rows
}

// unhex decodes a hex column, failing the test on bad input.
func unhex(t *testing.T, s string) []byte {
	t.Helper()

	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("bad hex %q: %v", s, err)
	}

	return b
}

// TestKeygenVectors checks key generation against the reference vectors,
// which cover balanced and unbalanced trees up to depth 255.
func TestKeygenVectors(t *testing.T) {
	t.Parallel()

	rows := readVectors(t, "keygen.csv", keygenVectorsFingerprint)
	for i, row := range rows {
		t.Run(strconv.Itoa(i)+"_"+row["structure"], func(t *testing.T) {
			t.Parallel()

			seed := unhex(t, row["seed"])
			structBytes := unhex(t, row["structure"])
			s := Structure{
				Shape: Shape(structBytes[0]),
				Depth: structBytes[1],
			}

			sk, err := GenerateKey(seed, mustTree(s))
			if err != nil {
				t.Fatalf("GenerateKey: %v", err)
			}

			wantSK := unhex(t, row["seckey"])
			if got := sk.Serialize(); !bytes.Equal(got, wantSK) {
				t.Fatalf("seckey\n got %x\nwant %x", got, wantSK)
			}

			wantPK := unhex(t, row["pubkey"])
			if got := sk.PubKey().Serialize(); !bytes.Equal(got, wantPK) {
				t.Fatalf("pubkey\n got %x\nwant %x", got, wantPK)
			}
		})
	}
}

// checkSignatureRow signs the row's message with its key and options,
// requires the exact reference signature, and requires it to verify.
func checkSignatureRow(t *testing.T, row map[string]string) {
	t.Helper()

	sk, err := ParsePrivateKey(unhex(t, row["seckey"]))
	if err != nil {
		t.Fatalf("ParsePrivateKey: %v", err)
	}
	pk, err := ParsePublicKey(unhex(t, row["pubkey"]))
	if err != nil {
		t.Fatalf("ParsePublicKey: %v", err)
	}
	if !bytes.Equal(sk.PubKey().Serialize(), pk.Serialize()) {
		t.Fatalf("pubkey does not match seckey")
	}

	msg := unhex(t, row["message"])
	ctx := unhex(t, row["ctx"])
	want := unhex(t, row["signature"])

	var opts []SignOption
	if row["opt_rand"] != "" {
		var aux [16]byte
		copy(aux[:], unhex(t, row["opt_rand"]))
		opts = append(opts, WithAuxRand(aux))
	}
	if row["state_ctr"] != "" {
		ctr, err := strconv.ParseUint(row["state_ctr"], 10, 64)
		if err != nil {
			t.Fatalf("bad state_ctr: %v", err)
		}
		opts = append(opts, WithStateCounter(ctr))
	}

	sig, err := sk.Sign(msg, ctx, opts...)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if !bytes.Equal(sig, want) {
		t.Fatalf("signature mismatch: got %d bytes, want %d\n"+
			" got %x\nwant %x", len(sig), len(want), sig, want)
	}

	if !Verify(msg, want, ctx, pk) {
		t.Fatalf("reference signature does not verify")
	}
}

// TestSignatureVectors checks that signing reproduces each reference
// signature byte for byte, and that verification accepts it.
func TestSignatureVectors(t *testing.T) {
	t.Parallel()

	rows := readVectors(
		t, "signatures_valid.csv", signatureVectorsFingerprint,
	)
	for i, row := range rows {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			checkSignatureRow(t, row)
		})
	}
}

// TestReferenceExtraVectors checks non-empty and maximum-length contexts,
// hedged stateless signing, deep unbalanced leaves, the last leaf of each
// shape, fallback past the last counter and depth-zero keys.
func TestReferenceExtraVectors(t *testing.T) {
	t.Parallel()

	rows := readVectors(
		t, "reference_extra.csv", extraVectorsFingerprint,
	)
	for _, row := range rows {
		t.Run(row["name"], func(t *testing.T) {
			t.Parallel()
			checkSignatureRow(t, row)
		})
	}
}
