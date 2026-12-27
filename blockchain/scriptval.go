// Copyright (c) 2013-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// txValidateItem holds a transaction along with which input to validate.
type txValidateItem struct {
	txInIndex int
	txIn      *wire.TxIn
	tx        *btcutil.Tx
	sigHashes *txscript.TxSigHashes

	// coin is what the input spends, and prevOuts has the coins of all inputs
	// of the transaction.
	coin     *SpentTxOut
	prevOuts *prevOuts

	// index is the position among the inputs that are validated together.
	// Only validateShared sets it.
	index int
}

// txValidator provides a type which asynchronously validates transaction
// inputs.  It provides several channels for communication and a processing
// function that is intended to be in run multiple goroutines.
type txValidator struct {
	validateChan chan *txValidateItem
	quitChan     chan struct{}
	resultChan   chan error
	flags        txscript.ScriptFlags
	sigCache     *txscript.SigCache
	hashCache    *txscript.HashCache
}

// sendResult sends the result of a script pair validation on the internal
// result channel while respecting the quit channel.  This allows orderly
// shutdown when the validation process is aborted early due to a validation
// error in one of the other goroutines.
func (v *txValidator) sendResult(result error) {
	select {
	case v.resultChan <- result:
	case <-v.quitChan:
	}
}

// validateItem runs the scripts of a single transaction input.
func (v *txValidator) validateItem(txVI *txValidateItem) error {
	return v.validateItemBatch(txVI, nil)
}

// validateItemBatch runs the scripts of a single transaction input. When batch
// is not nil, the BIP-340 checks are deferred to it, so a nil result only
// means the input is valid once batch.Verify holds (see
// txscript.SchnorrBatch).
func (v *txValidator) validateItemBatch(txVI *txValidateItem,
	batch *txscript.SchnorrBatch) error {

	// Create a new script engine for the script pair.
	txIn := txVI.txIn
	sigScript := txIn.SignatureScript
	witness := txIn.Witness
	pkScript := txVI.coin.PkScript
	inputAmount := txVI.coin.Amount
	vm, err := txscript.NewEngine(
		pkScript, txVI.tx.MsgTx(), txVI.txInIndex, v.flags,
		v.sigCache, txVI.sigHashes, inputAmount, txVI.prevOuts,
	)
	if err != nil {
		str := fmt.Sprintf("failed to parse input %s:%d which "+
			"references output %v - %v (input witness %x, input "+
			"script bytes %x, prev output script bytes %x)",
			txVI.tx.Hash(), txVI.txInIndex, txIn.PreviousOutPoint,
			err, witness, sigScript, pkScript)
		return ruleError(ErrScriptMalformed, str)
	}
	if batch != nil {
		vm.DeferSchnorrChecks(batch)
	}

	// Execute the script pair.
	if err := vm.Execute(); err != nil {
		str := fmt.Sprintf("failed to validate input %s:%d which "+
			"references output %v - %v (input witness %x, input "+
			"script bytes %x, prev output script bytes %x)",
			txVI.tx.Hash(), txVI.txInIndex, txIn.PreviousOutPoint,
			err, witness, sigScript, pkScript)
		return ruleError(ErrScriptValidation, str)
	}

	return nil
}

// validateHandler consumes items to validate from the internal validate channel
// and returns the result of the validation on the internal result channel. It
// must be run as a goroutine.
func (v *txValidator) validateHandler() {
	for {
		select {
		case txVI := <-v.validateChan:
			err := v.validateItem(txVI)
			v.sendResult(err)
			if err != nil {
				return
			}

		case <-v.quitChan:
			return
		}
	}
}

// validateSerial validates the scripts for all of the passed transaction inputs
// on the calling goroutine and returns the first failure in input order, with
// the same error as validateSerialExact. The BIP-340 checks are verified in
// batches; see batchChecker.
func (v *txValidator) validateSerial(items []*txValidateItem) error {
	c := newBatchChecker(v)
	for _, item := range items {
		if err := c.check(item); err != nil {
			return err
		}
	}
	return c.flush()
}

// batchFlush is the number of deferred BIP-340 checks at which a batchChecker
// verifies its batch. Larger batches save little more per signature, and
// smaller ones bound the work redone when one fails.
const batchFlush = 64

// batchChecker validates inputs one at a time with their BIP-340 checks
// deferred to a batch, which it verifies whenever it holds batchFlush checks
// and on flush.
//
// An input that runs to success adding no deferred check is valid as it
// stands. One that adds checks is pending until its batch is verified. So
// when a batch fails, the pending inputs are checked again exactly, in
// order, and the first error among them is the first error among all inputs
// checked so far. When an input fails with its checks deferred, the batch of
// the inputs before it is flushed in the same way, and then the input itself
// is checked exactly. Either way an input is only accepted on an exact check
// or a batch that holds, and checking goes on after an exact re-check that
// passes, so the result never depends on the batch code rejecting correctly.
type batchChecker struct {
	v       *txValidator
	batch   *txscript.SchnorrBatch
	pending []*txValidateItem

	// failed is the input that the last error is about.
	failed *txValidateItem
}

func newBatchChecker(v *txValidator) *batchChecker {
	return &batchChecker{v: v, batch: txscript.NewSchnorrBatch()}
}

// check validates one input, returning the first failure among the inputs
// checked since the last flush and this one.
func (c *batchChecker) check(item *txValidateItem) error {
	mark := c.batch.Len()
	if c.v.validateItemBatch(item, c.batch) == nil {
		if c.batch.Len() > mark {
			c.pending = append(c.pending, item)
		}
		if c.batch.Len() >= batchFlush {
			return c.flush()
		}
		return nil
	}

	c.batch.Truncate(mark)
	if err := c.flush(); err != nil {
		return err
	}
	c.failed = item
	return c.v.validateItem(item)
}

// flush verifies the batch and returns the first failure among the pending
// inputs, which it checks exactly if the batch does not hold.
func (c *batchChecker) flush() error {
	pending := c.pending
	ok := c.batch.Len() == 0 || c.batch.Verify()
	c.batch.Reset()
	c.pending = c.pending[:0]
	if ok {
		return nil
	}
	for _, item := range pending {
		c.failed = item
		if err := c.v.validateItem(item); err != nil {
			return err
		}
	}
	return nil
}

// validateSerialExact validates the scripts for all of the passed transaction
// inputs on the calling goroutine, verifying each signature as it is reached,
// and stops at the first failure.
func (v *txValidator) validateSerialExact(items []*txValidateItem) error {
	for _, item := range items {
		if err := v.validateItem(item); err != nil {
			return err
		}
	}

	return nil
}

// pieceSize is the number of inputs a validateParallel goroutine takes at a
// time. It is small and fixed so that expensive inputs that sit together are
// spread over the goroutines whatever the size of the block.
const pieceSize = 4

// validateParallel validates the scripts for all of the passed transaction
// inputs using one goroutine per processor core. The goroutines take pieces of
// pieceSize inputs from a shared counter and each checks them with its own
// batchChecker, so batches span pieces.
//
// The first failure found is returned. As with Validate, which failure that
// is depends on timing when several inputs are invalid; it is always the
// exact error of an invalid input.
func (v *txValidator) validateParallel(items []*txValidateItem) error {
	if len(items) == 0 {
		return nil
	}

	numPieces := (len(items) + pieceSize - 1) / pieceSize
	workers := min(max(1, runtime.NumCPU()), numPieces)

	var (
		next   atomic.Int64
		failed atomic.Bool
		errOut error
		once   sync.Once
		wg     sync.WaitGroup
	)
	fail := func(err error) {
		once.Do(func() { errOut = err })
		failed.Store(true)
	}
	for range workers {
		wg.Go(func() {
			c := newBatchChecker(v)
			for !failed.Load() {
				i := int(next.Add(1)) - 1
				if i >= numPieces {
					break
				}
				lo := i * pieceSize
				hi := min(lo+pieceSize, len(items))
				for _, item := range items[lo:hi] {
					if err := c.check(item); err != nil {
						fail(err)
						return
					}
				}
			}
			if failed.Load() {
				return
			}
			if err := c.flush(); err != nil {
				fail(err)
			}
		})
	}
	wg.Wait()

	return errOut
}

// validateShared validates the scripts for all of the passed transaction inputs
// on the calling goroutine and on those that offer finds.
//
// Before each piece of pieceSize inputs, a goroutine that sees work for another
// one offers it. An offer costs next to nothing if it is declined, and one that
// is accepted later still helps, so blocks are split when there are idle cores
// and only then.
//
// The result is the same as that of validateSerial, whoever helps. Pieces are
// taken in order, and after a failure every goroutine still finishes the inputs
// before the failed one that it has taken. So the first failure in input order
// is always found, and it is the one returned.
func (v *txValidator) validateShared(items []*txValidateItem,
	offer func(func()) bool) error {

	for i, item := range items {
		item.index = i
	}
	var (
		next   atomic.Int64
		wg     sync.WaitGroup
		mu     sync.Mutex
		errOut error

		// failed is the index of the first input known to be invalid.
		failed atomic.Int64
	)
	failed.Store(int64(len(items)))
	fail := func(c *batchChecker, err error) {
		mu.Lock()
		defer mu.Unlock()

		if i := int64(c.failed.index); i < failed.Load() {
			failed.Store(i)
			errOut = err
		}
	}

	var work func()
	work = func() {
		c := newBatchChecker(v)
		for {
			// The caller waits for its helpers, which count
			// themselves out when they are done.
			if next.Load()+pieceSize < failed.Load() {
				wg.Add(1)
				if !offer(func() { defer wg.Done(); work() }) {
					wg.Done()
				}
			}

			lo := next.Add(pieceSize) - pieceSize
			hi := min(lo+pieceSize, failed.Load())
			if lo >= hi {
				break
			}
			for _, item := range items[lo:hi] {
				if err := c.check(item); err != nil {
					// The inputs before it are done, and
					// those after it don't matter.
					fail(c, err)
					return
				}
			}
		}
		if err := c.flush(); err != nil {
			fail(c, err)
		}
	}
	work()
	wg.Wait()

	return errOut
}

// Validate validates the scripts for all of the passed transaction inputs using
// multiple goroutines, verifying each signature as it is reached.
func (v *txValidator) Validate(items []*txValidateItem) error {
	if len(items) == 0 {
		return nil
	}

	// Limit the number of goroutines to do script validation based on the
	// number of processor cores.  This helps ensure the system stays
	// reasonably responsive under heavy load.
	maxGoRoutines := runtime.NumCPU() * 3
	if maxGoRoutines <= 0 {
		maxGoRoutines = 1
	}
	if maxGoRoutines > len(items) {
		maxGoRoutines = len(items)
	}

	// Start up validation handlers that are used to asynchronously
	// validate each transaction input.
	for i := 0; i < maxGoRoutines; i++ {
		go v.validateHandler()
	}

	// Validate each of the inputs.  The quit channel is closed when any
	// errors occur so all processing goroutines exit regardless of which
	// input had the validation error.
	numInputs := len(items)
	currentItem := 0
	processedItems := 0
	for processedItems < numInputs {
		// Only send items while there are still items that need to
		// be processed.  The select statement will never select a nil
		// channel.
		var validateChan chan *txValidateItem
		var item *txValidateItem
		if currentItem < numInputs {
			validateChan = v.validateChan
			item = items[currentItem]
		}

		select {
		case validateChan <- item:
			currentItem++

		case err := <-v.resultChan:
			processedItems++
			if err != nil {
				close(v.quitChan)
				return err
			}
		}
	}

	close(v.quitChan)
	return nil
}

// newTxValidator returns a new instance of txValidator to be used for
// validating transaction scripts asynchronously.
func newTxValidator(flags txscript.ScriptFlags, sigCache *txscript.SigCache,
	hashCache *txscript.HashCache) *txValidator {

	return &txValidator{
		validateChan: make(chan *txValidateItem),
		quitChan:     make(chan struct{}),
		resultChan:   make(chan error),
		sigCache:     sigCache,
		hashCache:    hashCache,
		flags:        flags,
	}
}

// ValidateTransactionScripts validates the scripts for the passed transaction
// using multiple goroutines.
func ValidateTransactionScripts(tx *btcutil.Tx, utxoView *UtxoViewpoint,
	flags txscript.ScriptFlags, sigCache *txscript.SigCache,
	hashCache *txscript.HashCache) error {

	// The view may already have the inputs as spent.
	if IsCoinBase(tx) {
		return nil
	}
	coins := make([]SpentTxOut, len(tx.MsgTx().TxIn))
	for i, txIn := range tx.MsgTx().TxIn {
		utxo := utxoView.LookupEntry(txIn.PreviousOutPoint)
		if utxo == nil {
			return missingInput(tx, i)
		}
		coins[i] = utxo.spentTxOut()
	}
	prevOuts := newPrevOuts(tx.MsgTx(), coins)

	// First determine if segwit is active according to the scriptFlags. If
	// it isn't then we don't need to interact with the HashCache.
	segwitActive := flags&txscript.ScriptVerifyWitness == txscript.ScriptVerifyWitness

	// If the hashcache doesn't yet has the sighash midstate for this
	// transaction, then we'll compute them now so we can re-use them
	// amongst all worker validation goroutines.
	if segwitActive && tx.MsgTx().HasWitness() &&
		!hashCache.ContainsHashes(tx.Hash()) {
		hashCache.AddSigHashes(tx.MsgTx(), prevOuts)
	}

	var cachedHashes *txscript.TxSigHashes
	if segwitActive && tx.MsgTx().HasWitness() {
		// The same pointer to the transaction's sighash midstate will
		// be re-used amongst all validation goroutines. By
		// pre-computing the sighash here instead of during validation,
		// we ensure the sighashes
		// are only computed once.
		cachedHashes, _ = hashCache.GetSigHashes(tx.Hash())
	}

	// Collect all of the transaction inputs and required information for
	// validation.
	txIns := tx.MsgTx().TxIn
	txValItems := make([]*txValidateItem, 0, len(txIns))
	for txInIdx, txIn := range txIns {
		txVI := &txValidateItem{
			txInIndex: txInIdx,
			txIn:      txIn,
			tx:        tx,
			sigHashes: cachedHashes,
			coin:      &coins[txInIdx],
			prevOuts:  prevOuts,
		}
		txValItems = append(txValItems, txVI)
	}

	// Validate all of the inputs.
	validator := newTxValidator(flags, sigCache, hashCache)
	return validator.Validate(txValItems)
}

// prevOuts finds the coins of a transaction by outpoint. It is the PrevOutputFetcher for
// the scripts of the transaction, and safe for concurrent access.
type prevOuts struct {
	ins   []*wire.TxIn
	coins []wire.TxOut

	// next is the index after the one that was found last. Whoever wants all coins
	// asks for them in order.
	next atomic.Uint32
}

func newPrevOuts(tx *wire.MsgTx, spent []SpentTxOut) *prevOuts {
	coins := make([]wire.TxOut, len(spent))
	for i := range spent {
		coins[i] = wire.TxOut{
			Value: spent[i].Amount, PkScript: spent[i].PkScript,
		}
	}

	return &prevOuts{ins: tx.TxIn, coins: coins}
}

// FetchPrevOutput returns the coin of the input that spends an outpoint, or nil.
//
// NOTE: This is an implementation of the txscript.PrevOutputFetcher interface.
func (p *prevOuts) FetchPrevOutput(op wire.OutPoint) *wire.TxOut {
	next := int(p.next.Load())
	for i := range p.ins {
		i += next
		if i >= len(p.ins) {
			i -= len(p.ins)
		}
		if p.ins[i].PreviousOutPoint == op {
			if i+1 != next {
				p.next.Store(uint32(i+1) % uint32(len(p.ins)))
			}

			return &p.coins[i]
		}
	}

	return nil
}

// scriptMode says on which goroutines the scripts of a block run. The zero value
// uses one for each core.
type scriptMode struct {
	// serial uses only the calling goroutine. It is meant for callers that
	// already check several blocks at once.
	serial bool

	// offer is asked for more goroutines if serial is set and it isn't nil.
	// See BlockContext.ShareScripts.
	offer func(work func()) bool
}

// checkBlockScripts executes and validates the scripts for all transactions in
// the passed block. The coins that it spends are in the order of its inputs.
func checkBlockScripts(block *btcutil.Block, spent []SpentTxOut,
	scriptFlags txscript.ScriptFlags, sigCache *txscript.SigCache,
	hashCache *txscript.HashCache, mode scriptMode) error {

	segwitActive := scriptFlags&txscript.ScriptVerifyWitness == txscript.ScriptVerifyWitness
	txValItems := blockValidateItems(block, spent, scriptFlags, hashCache)

	// Validate all of the inputs.
	validator := newTxValidator(scriptFlags, sigCache, hashCache)
	validate := validator.validateParallel
	switch {
	case mode.serial && mode.offer != nil:
		validate = func(items []*txValidateItem) error {
			return validator.validateShared(items, mode.offer)
		}

	case mode.serial:
		validate = validator.validateSerial
	}
	start := time.Now()
	if err := validate(txValItems); err != nil {
		return err
	}
	elapsed := time.Since(start)

	log.Tracef("block %v took %v to verify", block.Hash(), elapsed)

	// If the HashCache is present, once we have validated the block, we no
	// longer need the cached hashes for these transactions, so we purge
	// them from the cache.
	if segwitActive && hashCache != nil {
		for _, tx := range block.Transactions() {
			if tx.MsgTx().HasWitness() {
				hashCache.PurgeSigHashes(tx.Hash())
			}
		}
	}

	return nil
}

// blockValidateItems collects the inputs of every transaction in the block,
// other than the coinbase, for script validation, adding their sighash
// midstates to hashCache when segwit is active.
func blockValidateItems(block *btcutil.Block, spent []SpentTxOut,
	scriptFlags txscript.ScriptFlags,
	hashCache *txscript.HashCache) []*txValidateItem {

	// First determine if segwit is active according to the scriptFlags. If
	// it isn't then we don't need to interact with the HashCache.
	segwitActive := scriptFlags&txscript.ScriptVerifyWitness == txscript.ScriptVerifyWitness

	// Collect all of the transaction inputs and required information for
	// validation for all transactions in the block into a single slice.
	txValItems := make([]*txValidateItem, 0, len(spent))
	items := make([]txValidateItem, len(spent))
	for _, tx := range block.Transactions()[1:] {
		txIns := tx.MsgTx().TxIn
		coins := spent[:len(txIns)]
		spent = spent[len(txIns):]
		prevOuts := newPrevOuts(tx.MsgTx(), coins)

		// If the HashCache is present, and it doesn't yet contain the
		// partial sighashes for this transaction, then we add the
		// sighashes for the transaction. This allows us to take
		// advantage of the potential speed savings due to the new
		// digest algorithm (BIP0143).
		var cachedHashes *txscript.TxSigHashes
		if segwitActive && tx.HasWitness() {
			if hashCache != nil {
				hash := tx.Hash()
				if !hashCache.ContainsHashes(hash) {
					hashCache.AddSigHashes(
						tx.MsgTx(), prevOuts,
					)
				}
				cachedHashes, _ = hashCache.GetSigHashes(hash)
			} else {
				cachedHashes = txscript.NewTxSigHashes(
					tx.MsgTx(), prevOuts,
				)
			}
		}

		for txInIdx, txIn := range txIns {
			item := &items[txInIdx]
			*item = txValidateItem{
				txInIndex: txInIdx,
				txIn:      txIn,
				tx:        tx,
				sigHashes: cachedHashes,
				coin:      &coins[txInIdx],
				prevOuts:  prevOuts,
			}
			txValItems = append(txValItems, item)
		}
		items = items[len(txIns):]
	}

	return txValItems
}
