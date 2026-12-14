// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// spendCommand is the spend command.
type spendCommand struct {
	treeOptions

	LeafIndex int      `long:"leafindex" description:"Index of the leaf to spend through, in the order of the tree command's output" required:"true"`
	PrevOut   string   `long:"prevout" description:"Output to spend, as TXID:VOUT" required:"true"`
	Amount    int64    `long:"amount" description:"Value of the output to spend, in satoshis" required:"true"`
	To        string   `long:"to" description:"Address to pay" required:"true"`
	Fee       int64    `long:"fee" description:"Fee, in satoshis" required:"true"`
	Sign      bool     `long:"sign" description:"Sign for a single-key leaf, with a WIF private key read from standard input"`
	Push      []string `long:"push" description:"Initial witness stack element as hex, for leaves that need no signature; repeat for each element, bottom first"`

	app *app
}

// spendOutput is what the spend command prints.
type spendOutput struct {
	TxID string `json:"txid"`
	Hex  string `json:"hex"`
}

// parseOutPoint parses an outpoint written as TXID:VOUT.
func parseOutPoint(s string) (*wire.OutPoint, error) {
	txid, vout, ok := strings.Cut(s, ":")
	if !ok {
		return nil, fmt.Errorf("prevout %q is not TXID:VOUT", s)
	}

	// NewHashFromStr accepts short strings, padding them with zeros;
	// a txid must be given in full.
	if len(txid) != 2*chainhash.HashSize {
		return nil, fmt.Errorf("prevout txid %q is not %d hex "+
			"characters", txid, 2*chainhash.HashSize)
	}
	hash, err := chainhash.NewHashFromStr(txid)
	if err != nil {
		return nil, fmt.Errorf("prevout txid: %w", err)
	}
	index, err := strconv.ParseUint(vout, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("prevout index: %w", err)
	}

	return wire.NewOutPoint(hash, uint32(index)), nil
}

// readWIF reads a WIF private key for the network from the first line of the
// app's standard input.
func (c *spendCommand) readWIF() (*btcutil.WIF, error) {
	line, err := bufio.NewReader(c.app.stdin).ReadString('\n')
	if err != nil && line == "" {
		return nil, fmt.Errorf("reading the WIF private key from "+
			"standard input: %w", err)
	}

	wif, err := btcutil.DecodeWIF(strings.TrimSpace(line))
	if err != nil {
		return nil, fmt.Errorf("private key: %w", err)
	}

	params, err := c.app.params()
	if err != nil {
		return nil, err
	}
	if !wif.IsForNet(params) {
		return nil, fmt.Errorf("private key is not for %s", params.Name)
	}

	return wif, nil
}

// Execute runs the spend command.
func (c *spendCommand) Execute(args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("unexpected arguments: %v", args)
	}
	if c.Sign == (len(c.Push) != 0) {
		return fmt.Errorf("give exactly one of --sign or --push")
	}

	params, err := c.app.params()
	if err != nil {
		return err
	}
	tree, err := c.build()
	if err != nil {
		return err
	}
	if c.LeafIndex < 0 || c.LeafIndex >= len(tree.LeafProofs) {
		return fmt.Errorf("leaf index %d is out of range: the tree "+
			"has %d leaves", c.LeafIndex, len(tree.LeafProofs))
	}
	proof := &tree.LeafProofs[c.LeafIndex]

	prevOut, err := parseOutPoint(c.PrevOut)
	if err != nil {
		return err
	}
	if c.Amount <= 0 || c.Fee < 0 || c.Fee >= c.Amount {
		return fmt.Errorf("the fee must be less than the amount, and " +
			"both positive")
	}

	to, err := address.DecodeAddress(c.To, params)
	if err != nil {
		return fmt.Errorf("to address: %w", err)
	}
	if !to.IsForNet(params) {
		return fmt.Errorf("to address is not for %s", params.Name)
	}
	toScript, err := txscript.PayToAddrScript(to)
	if err != nil {
		return err
	}

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(prevOut, nil, nil))
	tx.AddTxOut(wire.NewTxOut(c.Amount-c.Fee, toScript))

	pkScript := tree.PkScript()
	prevOuts := txscript.NewCannedPrevOutputFetcher(pkScript, c.Amount)
	sigHashes := txscript.NewTxSigHashes(tx, prevOuts)

	if c.Sign {
		wif, err := c.readWIF()
		if err != nil {
			return err
		}

		witness, err := txscript.P2MRWitnessSignature(
			tx, sigHashes, 0, c.Amount, pkScript, proof,
			txscript.SigHashDefault, wif.PrivKey,
		)
		if err != nil {
			return err
		}
		tx.TxIn[0].Witness = witness
	} else {
		stack := make([][]byte, len(c.Push))
		for i, pushHex := range c.Push {
			stack[i], err = hex.DecodeString(pushHex)
			if err != nil {
				return fmt.Errorf("push %d: %w", i, err)
			}
		}
		tx.TxIn[0].Witness = proof.Witness(stack...)
	}

	// Check the spend as a node with P2MR active would relay it.
	vm, err := txscript.NewEngine(
		pkScript, tx, 0, txscript.StandardVerifyFlags, nil, sigHashes,
		c.Amount, prevOuts,
	)
	if err != nil {
		return err
	}
	if err := vm.Execute(); err != nil {
		return fmt.Errorf("the spend does not verify: %w", err)
	}

	var buf bytes.Buffer
	if err := tx.Serialize(&buf); err != nil {
		return err
	}

	return writeJSON(c.app, spendOutput{
		TxID: tx.TxHash().String(),
		Hex:  hex.EncodeToString(buf.Bytes()),
	})
}
