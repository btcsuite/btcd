// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// knownHeaders are the filter headers at some heights, from filterHeaderCheckpoints of
// github.com/lightninglabs/neutrino/chainsync.
var knownHeaders = map[wire.BitcoinNet]map[int]string{
	chaincfg.MainNetParams.Net: {
		100000: "f28cbc1ab369eb01b7b5fe8bf59763ab" +
			"b73a31471fe404a26a06be4153aa7fa5",
		200000: "e5031471732f4fbfe7a25f6a03acc141" +
			"3300d5c56ae8e06b95046b8e4c0f32b3",
		300000: "1bd50220fcdde929ca3143c91d2dd9a9" +
			"bfedb38c452ba98dbb51e719bff8aa5b",
		400000: "5d973ab1f1c569c70deec1c1a8fb2e31" +
			"7a260f1656edb3b262c65f78ef192e3a",
		500000: "5d16ca293c9bdc0a9bc279b63f99fb66" +
			"1be38b095a59a44200a807caaa631a3c",
		600000: "bde0854d0b2f4386a860462547140e0c" +
			"6817f5b4b2ab515ef70e204e377598f8",
		660000: "08312375fabc082b17fa8ee88443feb3" +
			"50c19a34bb7483f94f7478fa4ad33032",
		900000: "8627fbbd8fb0acbcaac7f7360ee2d9e7" +
			"ef033350d1b509d4d49b4b6d3a69f447",
		930000: "8c0eb22b34748ba731062fb3bee7fa56" +
			"d0b0352d3f9fc234a111cd0c8a78d1a6",
	},
	chaincfg.TestNet3Params.Net: {
		100000: "97c0633f14625627fcd133250ad8cc52" +
			"5937e776b5f3fd272b06d02c58b65a1c",
		200000: "51aa817e5abe3acdcf103616b1a5736c" +
			"af84bc3773a7286e9081108ecc38cc87",
		400000: "4aab9b3d4312cd85cfcd48a08b36c440" +
			"2bfdc1e8395dcf4236c3029dfa837c48",
		600000: "713d9c9198e2dba0739e85aab6875cb9" +
			"51c36297b95a2d51131aa6919753b55d",
		800000: "0dafdff27269a70293c120b14b1f5e9a" +
			"72a5e8688098cfc6140b9d64f8325b99",
		1000000: "c2043fa2f6eb5f8f8d2c5584f743187f" +
			"36302ed86b62c302e31155f378da9c5f",
		1400000: "f9ae1750483d4c8ce82512616b1ded93" +
			"2886af46decb8d3e575907930542d9b3",
		1500000: "dc0cfa13daf09df9b8dbe7532f75ebdb" +
			"4255860b295016b2ca4b789394bc5090",
		1800000: "67083b2d5dfc9ca1415bffa14e43a5bb" +
			"e595e2e8b7ffbcc7a4ea78fa069a9c8d",
		1900000: "96a31467f9edcaa3297770bc6cdf6692" +
			"6d5d17dfad70cb0cac285bfe9075c494",
	},
	chaincfg.TestNet4Params.Net: {
		10000: "5bf92ba99cc9e4971e705ab3c4a2a78e" +
			"f0ea40986ab20f2c06ebfe7751e3fbb8",
		50000: "66592214f388e315256e5c6362750b85" +
			"8d580dec269500ecca7a4fbb8042b8e3",
	},
}
