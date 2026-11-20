// Copyright (c) 2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package chaincfg

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"math/big"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestInvalidHashStr ensures the newShaHashFromStr function panics when used to
// with an invalid hash string.
func TestInvalidHashStr(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Errorf("Expected panic for invalid hash, got nil")
		}
	}()
	newHashFromStr("banana")
}

// TestMustRegisterPanic ensures the mustRegister function panics when used to
// register an invalid network.
func TestMustRegisterPanic(t *testing.T) {
	t.Parallel()

	// Setup a defer to catch the expected panic to ensure it actually
	// paniced.
	defer func() {
		if err := recover(); err == nil {
			t.Error("mustRegister did not panic as expected")
		}
	}()

	// Intentionally try to register duplicate params to force a panic.
	mustRegister(&MainNetParams)
}

func TestRegisterHDKeyID(t *testing.T) {
	t.Parallel()

	// Ref: https://github.com/satoshilabs/slips/blob/master/slip-0132.md
	hdKeyIDZprv := []byte{0x02, 0xaa, 0x7a, 0x99}
	hdKeyIDZpub := []byte{0x02, 0xaa, 0x7e, 0xd3}

	if err := RegisterHDKeyID(hdKeyIDZpub, hdKeyIDZprv); err != nil {
		t.Fatalf("RegisterHDKeyID: expected no error, got %v", err)
	}

	got, err := HDPrivateKeyToPublicKeyID(hdKeyIDZprv)
	if err != nil {
		t.Fatalf("HDPrivateKeyToPublicKeyID: expected no error, got %v", err)
	}

	if !bytes.Equal(got, hdKeyIDZpub) {
		t.Fatalf("HDPrivateKeyToPublicKeyID: expected result %v, got %v",
			hdKeyIDZpub, got)
	}
}

func TestInvalidHDKeyID(t *testing.T) {
	t.Parallel()

	prvValid := []byte{0x02, 0xaa, 0x7a, 0x99}
	pubValid := []byte{0x02, 0xaa, 0x7e, 0xd3}
	prvInvalid := []byte{0x00}
	pubInvalid := []byte{0x00}

	if err := RegisterHDKeyID(pubInvalid, prvValid); err != ErrInvalidHDKeyID {
		t.Fatalf("RegisterHDKeyID: want err ErrInvalidHDKeyID, got %v", err)
	}

	if err := RegisterHDKeyID(pubValid, prvInvalid); err != ErrInvalidHDKeyID {
		t.Fatalf("RegisterHDKeyID: want err ErrInvalidHDKeyID, got %v", err)
	}

	if err := RegisterHDKeyID(pubInvalid, prvInvalid); err != ErrInvalidHDKeyID {
		t.Fatalf("RegisterHDKeyID: want err ErrInvalidHDKeyID, got %v", err)
	}

	// FIXME: The error type should be changed to ErrInvalidHDKeyID.
	if _, err := HDPrivateKeyToPublicKeyID(prvInvalid); err != ErrUnknownHDKeyID {
		t.Fatalf("HDPrivateKeyToPublicKeyID: want err ErrUnknownHDKeyID, got %v", err)
	}
}

func TestSigNetPowLimit(t *testing.T) {
	sigNetPowLimitHex, _ := hex.DecodeString(
		"00000377ae000000000000000000000000000000000000000000000000000000",
	)
	powLimit := new(big.Int).SetBytes(sigNetPowLimitHex)
	if sigNetPowLimit.Cmp(powLimit) != 0 {
		t.Fatalf("Signet PoW limit bits (%s) not equal to big int (%s)",
			sigNetPowLimit.Text(16), powLimit.Text(16))
	}

	if compactToBig(sigNetGenesisBlock.Header.Bits).Cmp(powLimit) != 0 {
		t.Fatalf("Signet PoW limit header bits (%d) not equal to big "+
			"int (%s)", sigNetGenesisBlock.Header.Bits,
			powLimit.Text(16))
	}
}

// TestSigNetMagic makes sure that the default signet has the expected bitcoin
// network magic.
func TestSigNetMagic(t *testing.T) {
	require.Equal(t, wire.SigNet, SigNetParams.Net)
}

// TestCustomSignetMagic checks the CompactSize boundary used by Bitcoin Core
// when deriving a custom signet's network magic.
func TestCustomSignetMagic(t *testing.T) {
	for _, test := range []struct {
		length int
		prefix []byte
	}{
		{length: 252, prefix: []byte{252}},
		{length: 253, prefix: []byte{0xfd, 0xfd, 0x00}},
	} {
		challenge := make([]byte, test.length)
		for i := range challenge {
			challenge[i] = byte(i)
		}
		preimage := append(test.prefix, challenge...)
		hash := chainhash.DoubleHashB(preimage)
		want := wire.BitcoinNet(binary.LittleEndian.Uint32(hash[:4]))
		got := CustomSignetParams(challenge, nil).Net
		require.Equal(t, want, got)
	}
}

// compactToBig is a copy of the blockchain.CompactToBig function. We copy it
// here so we don't run into a circular dependency just because of a test.
func compactToBig(compact uint32) *big.Int {
	// Extract the mantissa, sign bit, and exponent.
	mantissa := compact & 0x007fffff
	isNegative := compact&0x00800000 != 0
	exponent := uint(compact >> 24)

	// Since the base for the exponent is 256, the exponent can be treated
	// as the number of bytes to represent the full 256-bit number.  So,
	// treat the exponent as the number of bytes and shift the mantissa
	// right or left accordingly.  This is equivalent to:
	// N = mantissa * 256^(exponent-3)
	var bn *big.Int
	if exponent <= 3 {
		mantissa >>= 8 * (3 - exponent)
		bn = big.NewInt(int64(mantissa))
	} else {
		bn = big.NewInt(int64(mantissa))
		bn.Lsh(bn, 8*(exponent-3))
	}

	// Make it negative if the sign bit is set.
	if isNegative {
		bn = bn.Neg(bn)
	}

	return bn
}

// TestDeploymentsDefined makes sure that every deployment is fully defined on
// every default network. A deployment without a starter or ender would cause a
// nil pointer dereference as soon as the version bits state of that deployment
// is evaluated.
func TestDeploymentsDefined(t *testing.T) {
	sigNetParams := SigNetParams
	networks := []*Params{
		&MainNetParams, &RegressionNetParams, &TestNet3Params,
		&TestNet4Params, &SimNetParams, &sigNetParams,
	}

	for _, params := range networks {
		for id := range params.Deployments {
			deployment := &params.Deployments[id]
			require.NotNilf(
				t, deployment.DeploymentStarter, "%s: "+
					"deployment %d has no starter",
				params.Name, id,
			)
			require.NotNilf(
				t, deployment.DeploymentEnder, "%s: "+
					"deployment %d has no ender",
				params.Name, id,
			)
		}
	}
}

// TestConsensusCleanupNeverActive makes sure the BIP 54 consensus cleanup
// deployment cannot activate on any of the networks that don't define
// activation parameters for it.
func TestConsensusCleanupNeverActive(t *testing.T) {
	sigNetParams := SigNetParams
	networks := []*Params{
		&MainNetParams, &RegressionNetParams, &TestNet3Params,
		&TestNet4Params, &SimNetParams, &sigNetParams,
	}

	for _, params := range networks {
		deployment := params.Deployments[DeploymentConsensusCleanup]

		// The deployment uses the same version bit as Bitcoin Core.
		require.EqualValues(t, 3, deployment.BitNumber, params.Name)

		// The deployment must not be forced to be active and must not
		// use any of the speedy trial parameters, as those would defer
		// the transition to the failed state.
		require.Zero(t, deployment.AlwaysActiveHeight, params.Name)
		require.Zero(t, deployment.MinActivationHeight, params.Name)
		require.Zero(
			t, deployment.CustomActivationThreshold, params.Name,
		)

		// The time frame for signaling must have ended before the
		// genesis block of the network was created, which means the
		// deployment goes straight from defined to failed.
		dEnder := deployment.DeploymentEnder
		ender, ok := dEnder.(*MedianTimeDeploymentEnder)
		require.True(t, ok, params.Name)
		require.True(
			t, ender.EndTime().Before(
				params.GenesisBlock.Header.Timestamp,
			), params.Name,
		)
	}
}
