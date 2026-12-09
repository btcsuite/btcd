// Copyright (c) 2013-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package wire

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestServiceFlagStringer tests the stringized output for service flag types.
func TestServiceFlagStringer(t *testing.T) {
	tests := []struct {
		in   ServiceFlag
		want string
	}{
		{0, "0x0"},
		{SFNodeNetwork, "SFNodeNetwork"},
		{SFNodeGetUTXO, "SFNodeGetUTXO"},
		{SFNodeBloom, "SFNodeBloom"},
		{SFNodeWitness, "SFNodeWitness"},
		{SFNodeXthin, "SFNodeXthin"},
		{SFNodeBit5, "SFNodeBit5"},
		{SFNodeCF, "SFNodeCF"},
		{SFNode2X, "SFNode2X"},
		{SFNodeNetworkLimited, "SFNodeNetworkLimited"},
		{0xffffffff, "SFNodeNetwork|SFNodeGetUTXO|SFNodeBloom|SFNodeWitness|SFNodeXthin|SFNodeBit5|SFNodeCF|SFNode2X|SFNodeNetworkLimited|SFNodeP2PV2|0xfffff300"},
	}

	t.Logf("Running %d tests", len(tests))
	for i, test := range tests {
		result := test.in.String()
		if result != test.want {
			t.Errorf("String #%d\n got: %s want: %s", i, result,
				test.want)
			continue
		}
	}
}

// TestBitcoinNetStringer tests the stringized output for bitcoin net types.
func TestBitcoinNetStringer(t *testing.T) {
	tests := []struct {
		in   BitcoinNet
		want string
	}{
		{MainNet, "MainNet"},
		{TestNet, "TestNet"},
		{TestNet3, "TestNet3"},
		{TestNet4, "TestNet4"},
		{TestNet5, "TestNet5"},
		{SigNet, "SigNet"},
		{SimNet, "SimNet"},
		{0xffffffff, "Unknown BitcoinNet (4294967295)"},
	}

	t.Logf("Running %d tests", len(tests))
	for i, test := range tests {
		result := test.in.String()
		if result != test.want {
			t.Errorf("String #%d\n got: %s want: %s", i, result,
				test.want)
			continue
		}
	}
}

// TestBitcoinNetMagicBytes makes sure the bitcoin network constants result in
// the expected magic bytes at the start of a message. The constants are
// serialized in little endian byte order, so their bytes appear on the wire in
// the reverse order of how the constants are written in the source code.
func TestBitcoinNetMagicBytes(t *testing.T) {
	tests := []struct {
		net  BitcoinNet
		want []byte
	}{
		{MainNet, []byte{0xf9, 0xbe, 0xb4, 0xd9}},
		{TestNet, []byte{0xfa, 0xbf, 0xb5, 0xda}},
		{TestNet3, []byte{0x0b, 0x11, 0x09, 0x07}},
		{TestNet4, []byte{0x1c, 0x16, 0x3f, 0x28}},
		{TestNet5, []byte("FIVE")},
		{SigNet, []byte{0x0a, 0x03, 0xcf, 0x40}},
	}

	for _, test := range tests {
		var buf bytes.Buffer
		err := WriteMessage(
			&buf, NewMsgVerAck(), ProtocolVersion, test.net,
		)
		require.NoError(t, err, test.net)
		require.Equal(t, test.want, buf.Bytes()[:4], test.net)
	}
}

func TestHasFlag(t *testing.T) {
	tests := []struct {
		in    ServiceFlag
		check ServiceFlag
		want  bool
	}{
		{0, SFNodeNetwork, false},
		{SFNodeNetwork | SFNodeNetworkLimited | SFNodeWitness, SFNodeBloom, false},
		{SFNodeNetwork | SFNodeNetworkLimited | SFNodeWitness, SFNodeNetworkLimited, true},
	}

	for _, test := range tests {
		require.Equal(t, test.want, test.in.HasFlag(test.check))
	}
}
