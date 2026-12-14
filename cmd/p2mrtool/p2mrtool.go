// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// p2mrtool builds BIP-360 pay-to-merkle-root (P2MR) outputs and the
// transactions that spend them, using the txscript P2MR helpers. It is a
// development and test tool: it does not talk to a node or a wallet.
//
// Usage:
//
//	p2mrtool [network] tree  (--tree=JSON | --leaf=HEX...) [--allow-depth-zero]
//	p2mrtool [network] spend (--tree=JSON | --leaf=HEX...) --leafindex=N
//	         --prevout=TXID:VOUT --amount=SATS --to=ADDR --fee=SATS
//	         (--sign | --push=HEX...)
//
// The network defaults to regtest. The script tree is given either as JSON in
// the format of the BIP-360 test vectors (a leaf is an object with "script"
// and optionally "leafVersion", a branch is an array of two nodes), or as a
// list of base (0xc0) leaf scripts, which are arranged as by
// txscript.AssembleP2MRScriptTree. With --sign, spend reads a WIF private key
// from standard input, so that it does not appear in the process list.
package main

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"

	"github.com/btcsuite/btcd/chaincfg/v2"
	flags "github.com/jessevdk/go-flags"
)

// netOptions selects the network. Regtest is the default because P2MR is
// active there.
type netOptions struct {
	MainNet  bool `long:"mainnet" description:"Use the main network"`
	TestNet3 bool `long:"testnet" description:"Use the test network (version 3)"`
	TestNet4 bool `long:"testnet4" description:"Use the test network (version 4)"`
	SigNet   bool `long:"signet" description:"Use the signet network"`
	SimNet   bool `long:"simnet" description:"Use the simulation test network"`
}

// params returns the parameters of the selected network.
func (o *netOptions) params() (*chaincfg.Params, error) {
	var (
		params = &chaincfg.RegressionNetParams
		count  int
	)
	for _, n := range []struct {
		set    bool
		params *chaincfg.Params
	}{
		{o.MainNet, &chaincfg.MainNetParams},
		{o.TestNet3, &chaincfg.TestNet3Params},
		{o.TestNet4, &chaincfg.TestNet4Params},
		{o.SigNet, &chaincfg.SigNetParams},
		{o.SimNet, &chaincfg.SimNetParams},
	} {
		if n.set {
			params = n.params
			count++
		}
	}
	if count > 1 {
		return nil, fmt.Errorf("choose at most one network")
	}

	return params, nil
}

// p2mrActive reports whether this build of btcd always enforces the P2MR
// rules on the network. Before the rules are enforced, a P2MR output is an
// unknown witness program, which anyone can spend.
func p2mrActive(params *chaincfg.Params) bool {
	deployment := &params.Deployments[chaincfg.DeploymentP2MR]
	return deployment.EffectiveAlwaysActiveHeight() != math.MaxUint32
}

// app holds the global options and the streams the commands use.
type app struct {
	netOptions

	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
}

// newParser returns the command line parser of the tool.
func newParser(a *app) (*flags.Parser, error) {
	parser := flags.NewParser(
		&a.netOptions, flags.HelpFlag|flags.PassDoubleDash,
	)

	_, err := parser.AddCommand("tree", "Build a P2MR output",
		"Print the Merkle root, output script, address and control "+
			"blocks of a P2MR script tree, as JSON.",
		&treeCommand{app: a})
	if err != nil {
		return nil, err
	}

	_, err = parser.AddCommand("spend", "Spend a P2MR output",
		"Build a transaction that spends one P2MR output through one "+
			"leaf of its script tree, check it with the script "+
			"engine, and print it as JSON.",
		&spendCommand{app: a})
	if err != nil {
		return nil, err
	}

	return parser, nil
}

// run parses the arguments and runs the chosen command.
func run(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	a := &app{stdin: stdin, stdout: stdout, stderr: stderr}
	parser, err := newParser(a)
	if err != nil {
		return err
	}

	_, err = parser.ParseArgs(args)
	return err
}

func main() {
	err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)

	var flagsErr *flags.Error
	switch {
	case err == nil:

	case errors.As(err, &flagsErr) && flagsErr.Type == flags.ErrHelp:
		fmt.Println(err)

	default:
		fmt.Fprintln(os.Stderr, "p2mrtool:", err)
		os.Exit(1)
	}
}
