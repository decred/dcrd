// Copyright (c) 2015-2016 The btcsuite developers
// Copyright (c) 2015-2026 The Decred developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bytes"
	"fmt"

	"github.com/decred/dcrd/blockchain/stake/v5"
	"github.com/decred/dcrd/blockchain/standalone/v2"
	"github.com/decred/dcrd/chaincfg/chainhash"
	"github.com/decred/dcrd/chaincfg/v3"
	"github.com/decred/dcrd/database/v3"
	"github.com/decred/dcrd/dcrutil/v4"
	"github.com/decred/dcrd/txscript/v4"
	"github.com/decred/dcrd/wire"
)

// utxoSetDelta records a net change to the utxo set.
type utxoSetDelta struct {
	// count is the net change in the number of utxos.
	count int64

	// amount is the net change in the total value of all utxos.
	amount int64
}

// utxoViewCommitAssertions records expectations used when committing a utxo
// view.  It is only used when the commit assertions are enabled for a view.
type utxoViewCommitAssertions struct {
	// expectedModified records the outpoints of entries that are expected to
	// be modified according to the block assertions applied to the view.  It
	// is used when committing the view to ensure that all modified entries
	// were accounted for by those assertions.
	expectedModified map[wire.OutPoint]struct{}

	// expectedDelta records the net change to the utxo set the block assertions
	// expect committing the view to result in based only on the block data.
	expectedDelta utxoSetDelta
}

// UtxoViewpoint represents a view into the set of unspent transaction outputs
// from a specific point of view in the chain.  For example, it could be for
// the end of the main chain, some point in the history of the main chain, or
// down a side chain.
//
// The unspent outputs are needed by other transactions for things such as
// script validation and double spend prevention.
type UtxoViewpoint struct {
	cache    UtxoCacher
	entries  map[wire.OutPoint]*UtxoEntry
	bestHash chainhash.Hash

	// zeroConfOuts houses regular transaction tree outputs that are spent by
	// later transactions in the same block and are eligible to bypass cache
	// updates.  Eligible outputs are identified when prefetching the inputs,
	// before outputs from earlier transactions in the block are added to the
	// view.
	zeroConfOuts map[wire.OutPoint]struct{}

	// commitAssertions records expectations used when committing the view
	// according to the block assertions applied to the view.  It will be nil
	// unless enabled via [UtxoViewpoint.enableCommitAssertions].
	commitAssertions *utxoViewCommitAssertions
}

// BestHash returns the hash of the best block in the chain the view currently
// represents.
func (view *UtxoViewpoint) BestHash() *chainhash.Hash {
	return &view.bestHash
}

// SetBestHash sets the hash of the best block in the chain the view currently
// represents.
func (view *UtxoViewpoint) SetBestHash(hash *chainhash.Hash) {
	view.bestHash = *hash
}

// LookupEntry returns information about a given transaction output according to
// the current state of the view.  It will return nil if the passed output does
// not exist in the view or is otherwise not available such as when it has been
// disconnected during a reorg.
func (view *UtxoViewpoint) LookupEntry(outpoint wire.OutPoint) *UtxoEntry {
	return view.entries[outpoint]
}

// RemoveEntry removes the given transaction output from the current state of
// the view.  It will have no effect if the passed output does not exist in the
// view.
func (view *UtxoViewpoint) RemoveEntry(outpoint wire.OutPoint) {
	delete(view.entries, outpoint)
}

// enableCommitAssertions enables additional assertions when the view is
// committed to the utxo cache.  Specifically, it asserts that every entry
// marked modified in the view was expected to be modified according to the
// block assertions applied to the view.  The expectations are accumulated until
// the view is committed.
//
// It will panic if the view already has any commit assertion expectations
// recorded.
//
// It is only suitable for views that apply the block assertions before the view
// is committed.
func (view *UtxoViewpoint) enableCommitAssertions() {
	if view.commitAssertions == nil {
		view.commitAssertions = &utxoViewCommitAssertions{
			expectedModified: make(map[wire.OutPoint]struct{}),
		}
		return
	}

	ca := view.commitAssertions
	if numEntries := len(ca.expectedModified); numEntries != 0 {
		panicf("attempt to enable commit assertions on view@%s that already "+
			"has %d expected modified entries", view.BestHash(), numEntries)
	}
	if ca.expectedDelta.count != 0 || ca.expectedDelta.amount != 0 {
		panicf("attempt to enable commit assertions on view@%s that already "+
			"has utxo set delta expectations", view.BestHash())
	}
}

// expectModified records the entry for the provided outpoint is expected to be
// marked as modified when the view is committed.  It has no effect unless the
// commit assertions are enabled.
func (view *UtxoViewpoint) expectModified(outpoint *wire.OutPoint) {
	if view.commitAssertions != nil {
		view.commitAssertions.expectedModified[*outpoint] = struct{}{}
	}
}

// expectUtxoSetDelta records the expected change to the utxo set resulting from
// creating or spending an output when the view is committed.  It has no effect
// unless the commit assertions are enabled.
func (view *UtxoViewpoint) expectUtxoSetDelta(created bool, amount int64) {
	if view.commitAssertions == nil {
		return
	}

	var count int64 = 1
	if !created {
		count = -1
		amount = -amount
	}

	view.commitAssertions.expectedDelta.count += count
	view.commitAssertions.expectedDelta.amount += amount
}

// isTreasuryAddOutput returns true if the output is a treasury add.
func isTreasuryAddOutput(txType stake.TxType, txOutIdx uint32) bool {
	return txType == stake.TxTypeTAdd && txOutIdx == 0
}

// txOutsRange houses a range of transaction outputs to potentially add to a
// view.  The start and end index semantics are identical to slice ranges.
//
// In other words, start is inclusive and end is exclusive.
type txOutsRange struct {
	start, end uint32
}

// addTxOuts adds the given range of outputs in the passed transaction which are
// not provably unspendable to the view.  When the view already has entries for
// any of the outputs, they are marked unspent.  All fields will be updated for
// existing entries since it's possible it has changed during a reorg.
//
// The caller MUST have already ensured the provided range refers to outputs
// that actually exist.
//
// This function implements the common logic for [view.AddTxOut] and
// [view.AddTxOuts].
func (view *UtxoViewpoint) addTxOuts(tx *dcrutil.Tx, txOuts txOutsRange,
	blockHeight int64, blockIndex uint32, isTreasuryEnabled bool) {

	// Set encoded flags for the transaction.
	msgTx := tx.MsgTx()
	isCoinBase := standalone.IsCoinBaseTx(msgTx, isTreasuryEnabled)
	hasExpiry := msgTx.Expiry != wire.NoExpiryValue
	txType := stake.DetermineTxType(msgTx)
	tree := wire.TxTreeRegular
	if txType != stake.TxTypeRegular {
		tree = wire.TxTreeStake
	}
	flags := encodeUtxoFlags(isCoinBase, hasExpiry, txType)

	// Loop through the specified transaction outputs and add those which are
	// not provably unspendable.
	outpoint := wire.OutPoint{Hash: *tx.Hash(), Tree: tree}
	for txOutIdx := txOuts.start; txOutIdx < txOuts.end; txOutIdx++ {
		if isTreasuryAddOutput(txType, txOutIdx) {
			continue
		}

		txOut := msgTx.TxOut[txOutIdx]
		if txscript.IsUnspendable(txOut.Value, txOut.PkScript) {
			continue
		}

		// Update existing entries.  All fields are updated because it's
		// possible (although extremely unlikely) that the existing entry is
		// being replaced by a different transaction with the same hash.  This
		// is allowed so long as the previous transaction is fully spent.
		outpoint.Index = txOutIdx
		entry := view.LookupEntry(outpoint)
		if entry == nil {
			entry = new(UtxoEntry)
			view.entries[outpoint] = entry
		}
		entry.amount = txOut.Value
		entry.blockHeight = uint32(blockHeight)
		entry.blockIndex = blockIndex
		entry.scriptVersion = txOut.Version
		entry.packedFlags = flags
		entry.ticketMinOuts = nil
		if isTicketSubmissionOutput(txType, txOutIdx) {
			entry.ticketMinOuts = &ticketMinimalOutputs{
				data: make([]byte, serializeSizeForMinimalOutputs(tx)),
			}
			putTxToMinimalOutputs(entry.ticketMinOuts.data, tx)
		}

		// The referenced transaction output should always be marked as unspent
		// and modified when being added to the view.
		entry.state &^= utxoStateSpent | utxoStateSpentByZeroConf
		entry.state |= utxoStateModified

		// Deep copy the script when the script in the entry differs from the
		// one in the txout.  This is required since the txout script is a
		// subslice of the overall contiguous buffer that the msg tx houses for
		// all scripts within the tx and the entry may be added to the utxo
		// cache.  Adding it to the cache without the deep copy would prevent
		// all of the other tx scripts from getting garbage collected.
		if !bytes.Equal(entry.pkScript, txOut.PkScript) {
			entry.pkScript = nil
			scriptLen := len(txOut.PkScript)
			if scriptLen != 0 {
				entry.pkScript = make([]byte, scriptLen)
				copy(entry.pkScript, txOut.PkScript)
			}
		}
	}
}

// AddTxOut adds the specified output of the passed transaction to the view if
// it exists and is not provably unspendable.  When the view already has an
// entry for the output, it will be marked unspent.  All fields will be updated
// for existing entries since it's possible it has changed during a reorg.
func (view *UtxoViewpoint) AddTxOut(tx *dcrutil.Tx, txOutIdx uint32,
	blockHeight int64, blockIndex uint32, isTreasuryEnabled bool) {

	// Can't add an output for an out of bounds index.
	msgTx := tx.MsgTx()
	if txOutIdx >= uint32(len(msgTx.TxOut)) {
		return
	}

	txOuts := txOutsRange{txOutIdx, txOutIdx + 1}
	view.addTxOuts(tx, txOuts, blockHeight, blockIndex, isTreasuryEnabled)
}

// AddTxOuts adds all outputs in the passed transaction which are not provably
// unspendable to the view.  When the view already has entries for any of the
// outputs, they are simply marked unspent.  All fields will be updated for
// existing entries since it's possible it has changed during a reorg.
func (view *UtxoViewpoint) AddTxOuts(tx *dcrutil.Tx, blockHeight int64,
	blockIndex uint32, isTreasuryEnabled bool) {

	txOuts := txOutsRange{0, uint32(len(tx.MsgTx().TxOut))}
	view.addTxOuts(tx, txOuts, blockHeight, blockIndex, isTreasuryEnabled)
}

// PrevScript returns the script and script version associated with the provided
// previous outpoint along with a bool that indicates whether or not the
// requested entry exists.  This ensures the caller is able to distinguish
// between missing entries and empty v0 scripts.
func (view *UtxoViewpoint) PrevScript(prevOut *wire.OutPoint) (uint16, []byte, bool) {
	entry := view.LookupEntry(*prevOut)
	if entry == nil {
		return 0, nil, false
	}

	version := entry.ScriptVersion()
	pkScript := entry.PkScript()
	return version, pkScript, true
}

// PriorityInput returns the block height and amount associated with the
// provided previous outpoint along with a bool that indicates whether or not
// the requested entry exists.  This ensures the caller is able to distinguish
// missing entries from zero values.
func (view *UtxoViewpoint) PriorityInput(prevOut *wire.OutPoint) (int64, int64, bool) {
	entry := view.LookupEntry(*prevOut)
	if entry != nil && !entry.IsSpent() {
		return entry.BlockHeight(), entry.Amount(), true
	}

	return 0, 0, false
}

// utxoEntryToSpentTxOut converts the provided utxo entry to a spent txout for
// use in tracking all spent txouts for the spend journal.
func utxoEntryToSpentTxOut(entry *UtxoEntry) spentTxOut {
	// Populate the stxo details using the utxo entry.
	return spentTxOut{
		amount:        entry.Amount(),
		pkScript:      entry.PkScript(),
		ticketMinOuts: entry.ticketMinOuts,
		blockHeight:   uint32(entry.BlockHeight()),
		blockIndex:    entry.BlockIndex(),
		scriptVersion: entry.ScriptVersion(),
		packedFlags: encodeFlags(entry.IsCoinBase(), entry.HasExpiry(),
			entry.TransactionType()),
	}
}

// connectStakeTransaction updates the view by adding all new utxos created by
// the passed transaction from the stake transaction tree and marking all utxos
// that the transaction spends as spent.  In addition, when the 'stxos' argument
// is not nil, it will be updated to append an entry for each spent txout.
//
// It panics if the view does not contain the required utxos.
func (view *UtxoViewpoint) connectStakeTransaction(tx *dcrutil.Tx,
	blockHeight int64, blockIndex uint32, stxos *[]spentTxOut,
	isTreasuryEnabled bool) {

	// Treasurybase transactions don't have any inputs to spend or outputs to
	// add.
	//
	// NOTE: This check relies on the code already having validated that the
	// first transaction, and only the first transaction, in the stake tree is
	// the required treasurybase when the treasury agenda is active.
	msgTx := tx.MsgTx()
	if isTreasuryEnabled && blockIndex == 0 {
		return
	}

	// Treasury spends don't have any inputs to spend.
	isTreasurySpend := isTreasuryEnabled && stake.IsTSpend(msgTx)
	if isTreasurySpend {
		// Add the transaction's outputs as available utxos.
		view.AddTxOuts(tx, blockHeight, blockIndex, isTreasuryEnabled)
		return
	}

	// Spend the referenced utxos by marking them spent in the view and, if a
	// slice was provided for the spent txout details, append an entry to it.
	isVote := stake.IsSSGen(msgTx)
	for txInIdx, txIn := range msgTx.TxIn {
		// Ignore stakebase since it has no input.
		if isVote && txInIdx == 0 {
			continue
		}

		// Assert the referenced utxo exists in the view and it is not already
		// spent.
		prevOut := &txIn.PreviousOutPoint
		entry := view.entries[*prevOut]
		if entry == nil {
			panicf("view missing input %v (tree %v)", prevOut, prevOut.Tree)
		}
		if entry.IsSpent() {
			panicf("attempt to spend already spent output %v (tree %d)",
				*prevOut, prevOut.Tree)
		}

		// Only create the stxo details if requested.
		if stxos != nil {
			// Populate the stxo details using the utxo entry.
			*stxos = append(*stxos, utxoEntryToSpentTxOut(entry))
		}

		// Mark the entry as spent.  This is not done until after the relevant
		// details have been accessed since spending it might clear the fields
		// from memory in the future.
		entry.Spend()
	}

	// Add the transaction's outputs as available utxos.
	view.AddTxOuts(tx, blockHeight, blockIndex, isTreasuryEnabled)
}

// connectStakeTransactions updates the view by adding all new utxos created by
// the transactions in the stake transaction tree of the block and marking all
// utxos those same transactions spend as spent.  In addition, when the 'stxos'
// argument is not nil, it will be updated to append an entry for each spent
// txout.
//
// It panics if the view does not contain the required utxos.
func (view *UtxoViewpoint) connectStakeTransactions(block *dcrutil.Block,
	stxos *[]spentTxOut, isTreasuryEnabled bool) {

	// Connect all of the transactions in the stake transaction tree.
	for i, tx := range block.STransactions() {
		view.connectStakeTransaction(tx, block.Height(), uint32(i), stxos,
			isTreasuryEnabled)
	}
}

// connectRegularTransaction updates the view by adding all new utxos created by
// the passed transaction from the regular transaction tree and marking all
// utxos that the transaction spends as spent.
//
// When the 'stxos' argument is not nil, it will be updated to append an entry
// for each spent txout.
//
// It panics if the view does not contain the required utxos.
func (view *UtxoViewpoint) connectRegularTransaction(tx *dcrutil.Tx,
	blockHeight int64, blockIndex uint32, stxos *[]spentTxOut,
	isTreasuryEnabled bool) {

	// Coinbase transactions don't have any inputs to spend.
	msgTx := tx.MsgTx()
	if standalone.IsCoinBaseTx(msgTx, isTreasuryEnabled) {
		// Add the transaction's outputs as available utxos.
		view.AddTxOuts(tx, blockHeight, blockIndex, isTreasuryEnabled)
		return
	}

	// Spend the referenced utxos by marking them spent in the view and, if a
	// slice was provided for the spent txout details, append an entry to it.
	for _, txIn := range msgTx.TxIn {
		// Assert the referenced utxo exists in the view and it is not already
		// spent.
		prevOut := &txIn.PreviousOutPoint
		entry := view.entries[*prevOut]
		if entry == nil {
			panicf("view missing input %v (tree %v)", *prevOut, prevOut.Tree)
		}
		if entry.IsSpent() {
			panicf("attempt to spend already spent output %v (tree %d)",
				*prevOut, prevOut.Tree)
		}

		// Only create the stxo details if requested.
		if stxos != nil {
			// Populate the stxo details using the utxo entry.
			*stxos = append(*stxos, utxoEntryToSpentTxOut(entry))
		}

		// Mark the entry as spent.  This is not done until after the relevant
		// details have been accessed since spending it might clear the fields
		// from memory in the future.
		entry.Spend()

		// Mark eligible txouts that are spent by transaction inputs later in
		// the regular transaction tree of the same block as zero conf spends.
		if _, ok := view.zeroConfOuts[*prevOut]; ok {
			entry.state |= utxoStateSpentByZeroConf
		}
	}

	// Add the transaction's outputs as available utxos.
	view.AddTxOuts(tx, blockHeight, blockIndex, isTreasuryEnabled)
}

// connectRegularTransactions updates the view by adding all new utxos created
// by the transactions in the regular transaction tree of the block and marking
// all utxos those same transactions spend as spent.  It also marks all earlier
// eligible utxos spent by transactions later in the tree as zero confirmation
// spends.
//
// When the 'stxos' argument is not nil, it will be updated to append an entry
// for each spent txout.
//
// It panics if the view does not contain the required utxos.
func (view *UtxoViewpoint) connectRegularTransactions(block *dcrutil.Block,
	stxos *[]spentTxOut, isTreasuryEnabled bool) {

	// Connect all of the transactions in the regular transaction tree.
	regularTxns := block.Transactions()
	for i, tx := range regularTxns {
		view.connectRegularTransaction(tx, block.Height(), uint32(i), stxos,
			isTreasuryEnabled)
	}

	view.zeroConfOuts = nil
}

// disconnectTransactions updates the view by removing all utxos created by the
// transactions in either the regular or stake tree of the block, depending on
// the flag, and unspending all of the txos spent by those same transactions by
// using the provided spent txo information.
func (view *UtxoViewpoint) disconnectTransactions(block *dcrutil.Block,
	stxos []spentTxOut, stakeTree, isTreasuryEnabled bool) error {

	// Choose which transaction tree to use and the appropriate offset into the
	// spent transaction outputs that corresponds to them depending on the flag.
	// Transactions in the stake tree are spent before transactions in the
	// regular tree, thus skip all of the outputs spent by the regular tree when
	// disconnecting stake transactions.
	stxoIdx := len(stxos) - 1
	transactions := block.Transactions()
	numSpentRegularOutputs := countSpentRegularOutputs(block)
	if stakeTree {
		stxoIdx = len(stxos) - numSpentRegularOutputs - 1
		transactions = block.STransactions()
	}

	for txIdx := len(transactions) - 1; txIdx > -1; txIdx-- {
		tx := transactions[txIdx]
		txHash := tx.Hash()
		msgTx := tx.MsgTx()
		txType := stake.TxTypeRegular
		if stakeTree {
			txType = stake.DetermineTxType(msgTx)
		}
		isVote := txType == stake.TxTypeSSGen

		var isTreasuryBase, isTreasurySpend bool
		if isTreasuryEnabled {
			isTreasurySpend = txType == stake.TxTypeTSpend && stakeTree
			isTreasuryBase = txType == stake.TxTypeTreasuryBase && stakeTree &&
				txIdx == 0
		}

		// Treasurybase transactions don't have any inputs to spend or outputs
		// to add since their outputs are not represented as utxos.
		if isTreasuryBase {
			continue
		}

		tree := wire.TxTreeRegular
		if txType != stake.TxTypeRegular {
			tree = wire.TxTreeStake
		}

		isCoinBase := !stakeTree && txIdx == 0
		hasExpiry := msgTx.Expiry != wire.NoExpiryValue

		// It is instructive to note that there is no practical difference
		// between a utxo that does not exist and one that has been spent with a
		// pruned utxo set.  So, even though the outputs here technically no
		// longer exist, any missing entries are added to the view and marked
		// spent because the code relies on their existence in the view in order
		// to signal modifications have happened.
		outpoint := wire.OutPoint{Hash: *txHash, Tree: tree}
		for txOutIdx, txOut := range msgTx.TxOut {
			// Treasury adds and provably unspendable outputs are never
			// represented as utxos.
			if isTreasuryAddOutput(txType, uint32(txOutIdx)) ||
				txscript.IsUnspendable(txOut.Value, txOut.PkScript) {

				continue
			}

			outpoint.Index = uint32(txOutIdx)
			entry := view.entries[outpoint]
			if entry == nil {
				entry = &UtxoEntry{
					amount:        txOut.Value,
					blockHeight:   uint32(block.Height()),
					blockIndex:    uint32(txIdx),
					scriptVersion: txOut.Version,
					state:         utxoStateModified,
					packedFlags: encodeUtxoFlags(isCoinBase, hasExpiry,
						txType),
				}

				// Deep copy the script when the script in the entry differs
				// from the one in the txout.  This is required since the txout
				// script is a subslice of the overall contiguous buffer that
				// the msg tx houses for all scripts within the tx.  It is deep
				// copied here since this entry may be added to the utxo cache,
				// and we don't want the utxo cache holding the entry to prevent
				// all of the other tx scripts from getting garbage collected.
				if !bytes.Equal(entry.pkScript, txOut.PkScript) {
					entry.pkScript = nil
					scriptLen := len(txOut.PkScript)
					if scriptLen != 0 {
						entry.pkScript = make([]byte, scriptLen)
						copy(entry.pkScript, txOut.PkScript)
					}
				}

				if isTicketSubmissionOutput(txType, uint32(txOutIdx)) {
					entry.ticketMinOuts = &ticketMinimalOutputs{
						data: make([]byte, serializeSizeForMinimalOutputs(tx)),
					}
					putTxToMinimalOutputs(entry.ticketMinOuts.data, tx)
				}

				view.entries[outpoint] = entry
			}

			entry.Spend()

			// Mark eligible txouts that are spent by transaction inputs later
			// in the same block as zero conf spends.
			if _, ok := view.zeroConfOuts[outpoint]; ok {
				entry.state |= utxoStateSpentByZeroConf
			}
		}

		// Loop backwards through all of the transaction inputs (except for the
		// coinbase, treasurybase, and treasury spends which have no inputs) and
		// unspend the referenced txos.  This is necessary to match the order of
		// the spent txout entries.
		if isCoinBase || isTreasuryBase || isTreasurySpend {
			continue
		}
		for txInIdx := len(msgTx.TxIn) - 1; txInIdx > -1; txInIdx-- {
			// Ignore stakebase since it has no input.
			if isVote && txInIdx == 0 {
				continue
			}

			// Ensure the spent txout index is decremented to stay in sync with
			// the transaction input.
			stxo := &stxos[stxoIdx]
			stxoIdx--

			// When there is not already an entry for the referenced output in
			// the view, it means it was previously spent, so create a new utxo
			// entry in order to resurrect it.
			txIn := msgTx.TxIn[txInIdx]
			entry := view.entries[txIn.PreviousOutPoint]
			if entry == nil {
				entry = &UtxoEntry{
					amount:        txIn.ValueIn,
					pkScript:      stxo.pkScript,
					ticketMinOuts: stxo.ticketMinOuts,
					blockHeight:   stxo.blockHeight,
					blockIndex:    stxo.blockIndex,
					scriptVersion: stxo.scriptVersion,
					state:         utxoStateModified,
					packedFlags: encodeUtxoFlags(stxo.IsCoinBase(),
						stxo.HasExpiry(), stxo.TransactionType()),
				}

				view.entries[txIn.PreviousOutPoint] = entry
			}

			// Mark the existing referenced transaction output as unspent and
			// modified.
			entry.state &^= utxoStateSpent | utxoStateSpentByZeroConf
			entry.state |= utxoStateModified
		}
	}

	return nil
}

// disconnectRegularTransactions updates the view by removing all utxos created
// by the transactions in regular tree of the provided block and unspending all
// of the txos spent by those same transactions by using the provided spent txo
// information.
func (view *UtxoViewpoint) disconnectRegularTransactions(block *dcrutil.Block,
	stxos []spentTxOut, isTreasuryEnabled bool) error {

	err := view.disconnectTransactions(block, stxos, false, isTreasuryEnabled)
	view.zeroConfOuts = nil
	return err
}

// disconnectStakeTransactions updates the view by removing all utxos created
// by the transactions in stake tree of the provided block and unspending all
// of the txos spent by those same transactions by using the provided spent txo
// information.
func (view *UtxoViewpoint) disconnectStakeTransactions(block *dcrutil.Block,
	stxos []spentTxOut, isTreasuryEnabled bool) error {

	return view.disconnectTransactions(block, stxos, true, isTreasuryEnabled)
}

// disconnectDisapprovedBlock updates the view by disconnecting all of the
// transactions in the regular tree of the passed block.
//
// Disconnecting a transaction entails removing the utxos created by it and
// restoring the outputs spent by it with the help of the provided spent txo
// information.
//
// Note that the treasury flag must specify whether the agenda is active for the
// passed block rather than the block that disapproves it.
func (view *UtxoViewpoint) disconnectDisapprovedBlock(db database.DB,
	block *dcrutil.Block, isTreasuryEnabled bool) error {

	// Load all of the spent txos for the block from the database spend journal.
	var stxos []spentTxOut
	err := db.View(func(dbTx database.Tx) error {
		var err error
		stxos, err = dbFetchSpendJournalEntry(dbTx, block, isTreasuryEnabled)
		return err
	})
	if err != nil {
		return err
	}

	// Load all of the utxos referenced by the inputs for all transactions in
	// the block that are not already in the utxo view from the backing store.
	err = view.fetchRegularInputUtxos(block)
	if err != nil {
		return err
	}

	// Sanity check the correct number of stxos are provided.
	if len(stxos) != countSpentOutputs(block) {
		panicf("provided %v stxos for block %v (height %v) which spends %v "+
			"outputs", len(stxos), block.Hash(), block.MsgBlock().Header.Height,
			countSpentOutputs(block))
	}

	return view.disconnectRegularTransactions(block, stxos, isTreasuryEnabled)
}

// addSBSSViolations updates the view to add the outputs that older consensus
// rules allowed stake transactions to spend from the same block.
func (view *UtxoViewpoint) addSBSSViolations(params *chaincfg.Params,
	block *dcrutil.Block, isTreasuryEnabled bool) {

	// Nothing to do for blocks that do not have a violation.
	height := block.Height()
	violationHash := sbssViolationHash(params, height)
	if violationHash == nil {
		return
	}

	for idx, tx := range block.Transactions() {
		if *tx.Hash() == *violationHash {
			view.AddTxOut(tx, 0, height, uint32(idx), isTreasuryEnabled)
			return
		}
	}
}

// connectBlock updates the view by potentially disconnecting all of the
// transactions in the regular tree of the parent block of the passed block in
// the case the passed block disapproves the parent block, connecting all of
// transactions in both the regular and stake trees of the passed block, and
// setting the best hash for the view to the passed block.
//
// Connecting a transaction entails marking all utxos it spends as spent, and
// adding all of the new utxos created by it.
//
// Disconnecting a transaction entails removing the utxos created by it and
// restoring the outputs spent by it with the help of the provided spent txo
// information.
//
// In addition, when the 'stxos' argument is not nil, it will be updated to
// append an entry for each spent txout.
func (view *UtxoViewpoint) connectBlock(db database.DB, params *chaincfg.Params,
	block, parent *dcrutil.Block, stxos *[]spentTxOut, isTreasuryEnabled,
	isParentTreasuryEnabled bool) error {

	// Disconnect the transactions in the regular tree of the parent block if
	// the passed block disapproves it.
	if !headerApprovesParent(&block.MsgBlock().Header) {
		err := view.disconnectDisapprovedBlock(db, parent,
			isParentTreasuryEnabled)
		if err != nil {
			return err
		}
	}

	// Add utxo entries that were valid under old consensus rules but are no
	// longer valid and would therefore cause the block to be incorrectly
	// rejected.
	view.addSBSSViolations(params, block, isTreasuryEnabled)

	// Load all of the utxos referenced by the inputs for all transactions in
	// the block that are not already in the utxo view from the backing store.
	err := view.fetchInputUtxos(block, isTreasuryEnabled)
	if err != nil {
		return err
	}

	// Connect all of the transactions in both the regular and stake trees of
	// the block.  Notice that the stake tree is connected before the regular
	// tree.  This means that stake transactions are not able to redeem outputs
	// of transactions created in the regular tree of the same block, which is
	// important since the regular tree may be disapproved by the subsequent
	// block while the stake tree must remain valid.
	view.connectStakeTransactions(block, stxos, isTreasuryEnabled)
	view.connectRegularTransactions(block, stxos, isTreasuryEnabled)

	// Update the best hash for view to include this block since all of its
	// transactions have been connected.
	view.SetBestHash(block.Hash())
	return nil
}

// outpointIndex houses details about the outpoints spent and created by the
// regular transaction tree of a block and optionally those spent by the stake
// tree when applicable.
type outpointIndex struct {
	// spentOuts tracks all outpoints spent by the regular transaction tree of
	// the block and the index of the transaction that spent them.
	spentOuts map[wire.OutPoint]uint32

	// stakeSpentOuts optionally tracks all outpoints spent by the stake
	// transaction tree of the block.  Unlike the regular tree, the stake tree
	// is not affected by disapproval, so this is only applicable when
	// determining which outpoints the block decides the final state over the
	// regular tree of the parent that it disapproves.
	stakeSpentOuts map[wire.OutPoint]struct{}

	// createdOuts tracks all spendable outpoints created by the regular
	// transaction tree of the block and the index of the transaction that
	// created them.
	createdOuts map[wire.OutPoint]uint32
}

// addStakeSpends adds the outpoints spent by the stake tree of the provided
// block.  The block must be the block the index was created for.
func (idx *outpointIndex) addStakeSpends(block *dcrutil.Block) {
	numSpent := countSpentStakeOutputs(block)
	idx.stakeSpentOuts = make(map[wire.OutPoint]struct{}, numSpent)
	for _, tx := range block.STransactions() {
		for _, txIn := range tx.MsgTx().TxIn {
			prevOut := &txIn.PreviousOutPoint
			if isNullOutpoint(prevOut) {
				continue
			}
			idx.stakeSpentOuts[*prevOut] = struct{}{}
		}
	}
}

// modifies returns whether the provided outpoint is spent by the regular
// tree of the block, spent by the stake tree when applicable, or created by the
// regular tree.
//
// It always returns false for a nil index.
func (idx *outpointIndex) modifies(outpoint *wire.OutPoint) bool {
	if idx == nil {
		return false
	}
	if _, ok := idx.spentOuts[*outpoint]; ok {
		return true
	}
	if _, ok := idx.stakeSpentOuts[*outpoint]; ok {
		return true
	}
	_, ok := idx.createdOuts[*outpoint]
	return ok
}

// newOutpointIndex returns details about the outpoints spent and created by the
// regular transaction tree of the block.
//
// In particular, it includes all outputs spent and all spendable outputs
// created mapped to the index of the transaction that spent them or created
// them, respectively.
//
// An output spent more than once is associated with the last spender.  An
// output created more than once is associated with the last creator.  However,
// in practice, the consensus rule checks prevent both possibilities.
//
// This is only intended for use in assertions that run after all consensus
// rules have been enforced since it relies on facts those rules establish.
//
// Specifically, it panics if the first transaction in the tree is not a
// coinbase.
func newOutpointIndex(block *dcrutil.Block, isTreasuryEnabled bool) *outpointIndex {
	numRegularSpent := countSpentRegularOutputs(block)
	spentRegularOuts := make(map[wire.OutPoint]uint32, numRegularSpent)
	createdRegularOuts := make(map[wire.OutPoint]uint32)
	for txIdx, tx := range block.Transactions() {
		msgTx := tx.MsgTx()

		// Coinbases have no real inputs and are required to be a single input
		// that is a null outpoint instead.  That assumption is safe to use here
		// since other assertions double check the null outpoint requirement.
		//
		// Note that this intentionally only skips the first input of the
		// coinbase instead of the entire transaction even though they will only
		// consist of a single input.  This is done in order to ensure any error
		// in coinbase detection is unable to inadvertently allow additional
		// unexpected inputs.
		isCoinBase := txIdx == 0
		if isCoinBase && !standalone.IsCoinBaseTx(msgTx, isTreasuryEnabled) {
			panicf("block %s first tx %s is not a coinbase", block.Hash(),
				tx.Hash())
		}
		for txInIdx, txIn := range msgTx.TxIn {
			if isCoinBase && txInIdx == 0 {
				continue
			}
			spentRegularOuts[txIn.PreviousOutPoint] = uint32(txIdx)
		}

		// Track the transaction that creates each spendable output.
		outpoint := wire.OutPoint{Hash: *tx.Hash(), Tree: wire.TxTreeRegular}
		for txOutIdx, txOut := range msgTx.TxOut {
			if txscript.IsUnspendable(txOut.Value, txOut.PkScript) {
				continue
			}

			outpoint.Index = uint32(txOutIdx)
			createdRegularOuts[outpoint] = uint32(txIdx)
		}
	}

	return &outpointIndex{
		spentOuts:   spentRegularOuts,
		createdOuts: createdRegularOuts,
	}
}

// blockUtxoViewAsserter houses details needed to assert that a utxo view is
// consistent with the completed transition that connects or disconnects a
// block.
type blockUtxoViewAsserter struct {
	view        *UtxoViewpoint
	params      *chaincfg.Params
	block       *dcrutil.Block
	outpointIdx *outpointIndex

	// decidedByIdx houses outpoints whose final state is decided elsewhere and
	// are therefore not asserted by this instance.  It is nil when it does not
	// apply.
	//
	// This applies when the block disapproves its parent because the last
	// operation applied to an outpoint decides its final state and disapproval
	// undoes the effects of the regular tree outpoints of the disapproved
	// parent.
	//
	// When connecting, the disapproving block takes precedence over the parent,
	// because the block is connected after the regular tree of the parent is
	// disconnected.  So, it is the outpoints created or spent by the regular
	// tree and spent by the stake tree of the disapproving block in that case.
	//
	// When disconnecting, the parent takes precedence over the block because
	// the parent is reconnected after the block is disconnected.  So, it is the
	// regular tree of the disapproved parent in that case.  The stake tree is
	// not affected by disapproval and is not allowed to spend from the regular
	// tree of the same block, so no additional handling is needed for it when
	// disconnecting.
	//
	// The relevant skipped outpoints are asserted by a separate instance for
	// the block that decides the final state.
	decidedByIdx *outpointIndex

	isTreasuryEnabled bool
	isDisconnect      bool
}

// assertTreeInputs panics if the utxo view is not consistent with the completed
// transition represented by the inputs in the specified tree of the block
// associated with the block utxo view asserter.
//
// In particular, every non-excepted input must have a corresponding entry in
// the view with the expected details.  The entries must be spent when
// connecting and unspent when disconnecting since the inputs are restored in
// that case.
//
// The only exceptions are inputs that intentionally have no real inputs,
// historical violations, and outpoints that are decided elsewhere.
func (a *blockUtxoViewAsserter) assertTreeInputs(stakeTree bool) {
	block := a.block
	treeName := "regular"
	transactions := block.Transactions()
	if stakeTree {
		treeName = "stake"
		transactions = block.STransactions()
	}

	for txIdx, tx := range transactions {
		msgTx := tx.MsgTx()
		txType := stake.TxTypeRegular
		if stakeTree {
			txType = stake.DetermineTxType(msgTx)
		}
		isCoinBase := !stakeTree && txIdx == 0

		for txInIdx, txIn := range msgTx.TxIn {
			// Coinbases, the stakebase of votes, treasurybases, and treasury
			// spends have no real inputs and are required to be a null outpoint
			// instead.  All other inputs are required to be real non-null
			// outpoints.
			//
			// Note that this intentionally only skips the first input of
			// coinbases, treasurybases, and treasury spends instead of the
			// entire transaction even though they will only consist of a single
			// input.  This is done in order to ensure any error in transaction
			// type detection is unable to inadvertently allow additional
			// unexpected inputs.
			prevOut := &txIn.PreviousOutPoint
			wantNullOut := txInIdx == 0 && (isCoinBase || txType ==
				stake.TxTypeSSGen || txType == stake.TxTypeTreasuryBase ||
				txType == stake.TxTypeTSpend)
			if gotNull := isNullOutpoint(prevOut); gotNull != wantNullOut {
				op := "null outpoint"
				if !gotNull {
					op = fmt.Sprintf("non-null outpoint %s (tree %d)", prevOut,
						prevOut.Tree)
				}
				panicf("block %s %s tree idx %d: tx %s:%d spends %v",
					block.Hash(), treeName, txIdx, tx.Hash(), txInIdx, op)
			}
			if wantNullOut {
				continue
			}

			// Every real input is expected to change the utxo set with the
			// exception of historical SBSS violations since the outputs they
			// spent were never in the utxo set to begin with.
			//
			// The spent output is restored when disconnecting and removed when
			// connecting.
			isHistoricalSBSS := stakeTree && prevOut.Index == 0 &&
				prevOut.Tree == wire.TxTreeRegular &&
				isSBSSViolation(a.params, block.Height(), &prevOut.Hash)
			if !isHistoricalSBSS {
				a.view.expectUtxoSetDelta(a.isDisconnect, txIn.ValueIn)
			}

			// The final state of outpoints spent or created by the regular tree
			// of a reconnected parent is decided by the parent.
			if a.isDisconnect && a.decidedByIdx.modifies(prevOut) {
				continue
			}

			// Ensure regular tree transactions that spend outputs created by
			// the regular tree of the same block only spend outputs created by
			// earlier transactions.
			//
			// This is guaranteed by the explicit spend ordering checks which
			// also prevent a new transaction from replacing an existing one
			// with the same hash when an earlier transaction spends the final
			// output of the existing one.
			//
			// When disconnecting, outputs created by the block are removed,
			// including the historical SBSS violations, so the final state of
			// the outpoint is decided by the output assertions.
			if !stakeTree && prevOut.Tree == wire.TxTreeRegular {
				creatorIdx, created := a.outpointIdx.createdOuts[*prevOut]
				if created && creatorIdx >= uint32(txIdx) {
					panicf("block %s %s tree idx %d: tx %s:%d spending input "+
						"%v (tree %d): input spends output created by tx idx "+
						"%d that is not earlier in the regular tree",
						block.Hash(), treeName, txIdx, tx.Hash(), txInIdx,
						prevOut, prevOut.Tree, creatorIdx)
				}
				if a.isDisconnect && created {
					continue
				}
			}
			if a.isDisconnect && isHistoricalSBSS {
				continue
			}

			// Every input must have an entry in the view.
			entry := a.view.entries[*prevOut]
			if entry == nil {
				panicf("block %s %s tree idx %d: tx %s:%d spending input %v "+
					"(tree %d): input is missing from utxo view", block.Hash(),
					treeName, txIdx, tx.Hash(), txInIdx, prevOut, prevOut.Tree)
			}

			// All inputs must be marked spent when connecting and unspent when
			// disconnecting with an exception for historical SBSS violations.
			//
			// Without this exception, the assertion would panic for these
			// historical violations.  This demonstrates the assertion would
			// have caught the underlying issue had it been in place, even
			// though it does not explicitly check the condition that originally
			// allowed them.
			wantSpent := !a.isDisconnect
			if entry.IsSpent() != wantSpent && !isHistoricalSBSS {
				panicf("block %s %s tree idx %d: tx %s:%d spending input %v "+
					"(tree %d): spent state mismatch (entry %v, want %v)",
					block.Hash(), treeName, txIdx, tx.Hash(), txInIdx, prevOut,
					prevOut.Tree, entry.IsSpent(), wantSpent)
			}

			// All inputs must be marked modified.
			a.view.expectModified(prevOut)
			if !entry.isModified() {
				panicf("block %s %s tree idx %d: tx %s:%d spending input %v "+
					"(tree %d): utxo is not marked modified", block.Hash(),
					treeName, txIdx, tx.Hash(), txInIdx, prevOut, prevOut.Tree)
			}

			// The entry details must match the input witness details.
			if entry.Amount() != txIn.ValueIn {
				panicf("block %s %s tree idx %d: tx %s:%d spending input %v "+
					"(tree %d): utxo amount mismatch (entry %d, input witness "+
					"%d)", block.Hash(), treeName, txIdx, tx.Hash(), txInIdx,
					prevOut, prevOut.Tree, entry.Amount(), txIn.ValueIn)
			}
			if entry.BlockHeight() != int64(txIn.BlockHeight) {
				panicf("block %s %s tree idx %d: tx %s:%d spending input %v "+
					"(tree %d): utxo block height mismatch (entry %d, input "+
					"witness %d)", block.Hash(), treeName, txIdx, tx.Hash(),
					txInIdx, prevOut, prevOut.Tree, entry.BlockHeight(),
					int64(txIn.BlockHeight))
			}
			if entry.BlockIndex() != txIn.BlockIndex {
				panicf("block %s %s tree idx %d: tx %s:%d spending input %v "+
					"(tree %d): utxo block index mismatch (entry %d, input "+
					"witness %d)", block.Hash(), treeName, txIdx, tx.Hash(),
					txInIdx, prevOut, prevOut.Tree, entry.BlockIndex(),
					txIn.BlockIndex)
			}

			// Stake transactions must not spend transactions from the same
			// block with an exception for historical SBSS violations.
			if stakeTree && int64(txIn.BlockHeight) == block.Height() &&
				!isHistoricalSBSS {

				panicf("block %s %s tree idx %d: tx %s:%d spending input %v "+
					"(tree %d): stake tx spends output from same block",
					block.Hash(), treeName, txIdx, tx.Hash(), txInIdx, prevOut,
					prevOut.Tree)
			}
		}
	}
}

// assertRegularInputs panics if the utxo view is not consistent with the
// completed transition represented by the inputs in the regular tree of the
// block associated with the block utxo view asserter.
//
// See [blockUtxoViewAsserter.assertTreeInputs] for details.
func (a *blockUtxoViewAsserter) assertRegularInputs() {
	const stakeTree = false
	a.assertTreeInputs(stakeTree)
}

// assertStakeInputs panics if the utxo view is not consistent with the
// completed transition represented by the inputs in the stake tree of the block
// associated with the block utxo view asserter.
//
// See [blockUtxoViewAsserter.assertTreeInputs] for details.
func (a *blockUtxoViewAsserter) assertStakeInputs() {
	const stakeTree = true
	a.assertTreeInputs(stakeTree)
}

// assertTreeOutputs panics if the utxo view is not consistent with the
// completed transition represented by the outputs in the specified tree of the
// block associated with the block utxo view asserter.
//
// In particular, every created spendable output must have a corresponding entry
// in the view with the expected details and spent state.  The entries must be
// unspent unless a later transaction in the regular tree spends them when
// connecting and must be spent when disconnecting since the outputs are removed
// in that case.
//
// Similarly, every output that does not create a spendable output, such as
// unspendable outputs and treasurybase transactions, must not have an entry in
// the view.
//
// The only exceptions are outputs that are decided elsewhere.  For example,
// outputs that are decided by the parent block when a disapproving block is
// disconnected.
func (a *blockUtxoViewAsserter) assertTreeOutputs(stakeTree bool) {
	block := a.block
	txTree := wire.TxTreeRegular
	treeName := "regular"
	transactions := block.Transactions()
	if stakeTree {
		txTree = wire.TxTreeStake
		treeName = "stake"
		transactions = block.STransactions()
	}

	for txIdx, tx := range transactions {
		msgTx := tx.MsgTx()
		txType := stake.TxTypeRegular
		if stakeTree {
			txType = stake.DetermineTxType(msgTx)
		}

		// Treasurybase transactions don't create any utxos, so their outputs
		// must not have entries.
		if stakeTree && a.isTreasuryEnabled && txIdx == 0 {
			outpoint := wire.OutPoint{Hash: *tx.Hash(), Tree: txTree}
			for txOutIdx := range msgTx.TxOut {
				outpoint.Index = uint32(txOutIdx)
				if a.view.entries[outpoint] != nil {
					panicf("block %s %s tree idx %d: output %v: unexpected "+
						"treasurybase output exists in utxo view", block.Hash(),
						treeName, txIdx, outpoint)
				}
			}

			continue
		}

		// Determine the expected encoded utxo flags.
		isCoinBase := !stakeTree && txIdx == 0
		hasExpiry := msgTx.Expiry != wire.NoExpiryValue
		wantPackedFlags := encodeUtxoFlags(isCoinBase, hasExpiry, txType)

		outpoint := wire.OutPoint{Hash: *tx.Hash(), Tree: txTree}
		for txOutIdx, txOut := range msgTx.TxOut {
			// Treasury adds and provably unspendable outputs are never
			// represented as utxos, so they must not have entries.
			outpoint.Index = uint32(txOutIdx)
			if isTreasuryAddOutput(txType, uint32(txOutIdx)) ||
				txscript.IsUnspendable(txOut.Value, txOut.PkScript) {

				if a.view.entries[outpoint] != nil {
					outputName := "unspendable"
					if isTreasuryAddOutput(txType, uint32(txOutIdx)) {
						outputName = "treasury add"
					}
					panicf("block %s %s tree idx %d: output %v: %v output "+
						"exists in utxo view", block.Hash(), treeName, txIdx,
						outpoint, outputName)
				}

				continue
			}

			// Every spendable output is expected to change the utxo set.  The
			// output is created when connecting and removed when disconnecting.
			a.view.expectUtxoSetDelta(!a.isDisconnect, txOut.Value)

			// The final state of outpoints spent or created by the regular tree
			// of a reconnected parent is decided by the parent.
			if a.isDisconnect && a.decidedByIdx.modifies(&outpoint) {
				continue
			}

			entry := a.view.entries[outpoint]
			if entry == nil {
				panicf("block %s %s tree idx %d: output %v: output is missing "+
					"from utxo view", block.Hash(), treeName, txIdx, outpoint)
			}

			// Outputs that are spent later in the regular tree must be marked
			// spent when connecting and all others must be marked unspent.
			//
			// Disconnecting removes all outputs, so they must all be marked
			// spent.
			spenderIdx, spent := a.outpointIdx.spentOuts[outpoint]
			spent = spent && !stakeTree
			wantSpent := a.isDisconnect || (spent && spenderIdx > uint32(txIdx))
			if entry.IsSpent() != wantSpent {
				panicf("block %s %s tree idx %d: output %v: spent state "+
					"mismatch (entry %v, want %v)", block.Hash(), treeName,
					txIdx, outpoint, entry.IsSpent(), wantSpent)
			}

			// All outputs must be marked modified.
			a.view.expectModified(&outpoint)
			if !entry.isModified() {
				panicf("block %s %s tree idx %d: output %v: utxo is not "+
					"marked modified", block.Hash(), treeName, txIdx, outpoint)
			}

			// The entry details must match the output details.
			if entry.Amount() != txOut.Value {
				panicf("block %s %s tree idx %d: output %v: amount mismatch "+
					"(entry %d, tx output %d)", block.Hash(), treeName, txIdx,
					outpoint, entry.Amount(), txOut.Value)
			}
			if entry.ScriptVersion() != txOut.Version {
				panicf("block %s %s tree idx %d: output %v: script version "+
					"mismatch (entry %d, tx output %d)", block.Hash(), treeName,
					txIdx, outpoint, entry.ScriptVersion(), txOut.Version)
			}
			if !bytes.Equal(entry.PkScript(), txOut.PkScript) {
				panicf("block %s %s tree idx %d: output %v: public key script "+
					"mismatch (entry %x, tx output %x)", block.Hash(), treeName,
					txIdx, outpoint, entry.PkScript(), txOut.PkScript)
			}
			if entry.BlockHeight() != block.Height() {
				panicf("block %s %s tree idx %d: output %v: block height "+
					"mismatch (entry %d, block %d)", block.Hash(), treeName,
					txIdx, outpoint, entry.BlockHeight(), block.Height())
			}
			if entry.BlockIndex() != uint32(txIdx) {
				panicf("block %s %s tree idx %d: output %v: block index "+
					"mismatch (entry %d, tx idx %d)", block.Hash(), treeName,
					txIdx, outpoint, entry.BlockIndex(), uint32(txIdx))
			}
			if entry.packedFlags != wantPackedFlags {
				panicf("block %s %s tree idx %d: output %v: packed flags "+
					"mismatch (entry %x, want %x)", block.Hash(), treeName,
					txIdx, outpoint, entry.packedFlags, wantPackedFlags)
			}

			wantMinOuts := isTicketSubmissionOutput(txType, uint32(txOutIdx))
			hasMinOuts := entry.ticketMinOuts != nil
			if hasMinOuts != wantMinOuts {
				panicf("block %s %s tree idx %d: output %v: ticket minimal "+
					"outputs presence mismatch (entry present %v, want %v)",
					block.Hash(), treeName, txIdx, outpoint, hasMinOuts,
					wantMinOuts)
			}
			if wantMinOuts {
				wantData := make([]byte, serializeSizeForMinimalOutputs(tx))
				written := putTxToMinimalOutputs(wantData, tx)
				if wantLen := len(wantData); written != wantLen {
					panicf("block %s %s tree idx %d: output %v: ticket minimal"+
						" outputs serialization size mismatch (written %d, "+
						"expected %d)", block.Hash(), treeName, txIdx, outpoint,
						written, wantLen)
				}

				if !bytes.Equal(entry.ticketMinOuts.data, wantData) {
					panicf("block %s %s tree idx %d: output %v: ticket minimal"+
						" outputs data mismatch (entry size %d, expected size "+
						"%d)", block.Hash(), treeName, txIdx, outpoint,
						len(entry.ticketMinOuts.data), len(wantData))
				}
			}
		}
	}
}

// assertRegularOutputs panics if the utxo view is not consistent with the
// completed transition represented by the outputs in the regular tree of the
// block associated with the block utxo view asserter.
//
// See [blockUtxoViewAsserter.assertTreeOutputs] for details.
func (a *blockUtxoViewAsserter) assertRegularOutputs() {
	const stakeTree = false
	a.assertTreeOutputs(stakeTree)
}

// assertStakeOutputs panics if the utxo view is not consistent with the
// completed transition represented by the outputs in the stake tree of the
// block associated with the block utxo view asserter.
//
// See [blockUtxoViewAsserter.assertTreeOutputs] for details.
func (a *blockUtxoViewAsserter) assertStakeOutputs() {
	const stakeTree = true
	a.assertTreeOutputs(stakeTree)
}

// makeBlockUtxoViewAsserter returns a utxo block view asserter for the provided
// parameters.
func makeBlockUtxoViewAsserter(view *UtxoViewpoint, params *chaincfg.Params,
	block *dcrutil.Block, isTreasuryEnabled bool) blockUtxoViewAsserter {

	return blockUtxoViewAsserter{
		view:              view,
		params:            params,
		block:             block,
		isTreasuryEnabled: isTreasuryEnabled,
		outpointIdx:       newOutpointIndex(block, isTreasuryEnabled),
	}
}

// assertBlockConnected panics if the utxo view is not consistent with the
// completed transition that connected the passed block.
//
// In particular, all transaction inputs must reference spent and modified
// outputs, all spendable transaction outputs must have corresponding entries
// with the expected details and spent state, and outputs that are never
// represented as utxos must not have entries.  When the block disapproves its
// parent, the regular tree of the parent is disconnected as a part of the
// transition.  The assertions also verify that transition while accounting for
// the fact that the connecting block takes precedence over the parent for any
// outpoint it spends or creates.
//
// This function must only be used to assert internal invariants for a fully
// validated block whose transactions have been applied to the view.
func (view *UtxoViewpoint) assertBlockConnected(params *chaincfg.Params,
	block, parent *dcrutil.Block, isTreasuryEnabled, isParentTreasuryEnabled bool) {

	a := makeBlockUtxoViewAsserter(view, params, block, isTreasuryEnabled)
	if !headerApprovesParent(&block.MsgBlock().Header) {
		// The final state of outpoints is decided by the child when connecting
		// a block that disapproves its parent.
		//
		// The stake tree is not affected by disapproval, so any outpoint it
		// spends takes precedence over the inputs restored for the parent.
		a.outpointIdx.addStakeSpends(block)
		decidedByIdx := a.outpointIdx

		p := makeBlockUtxoViewAsserter(view, params, parent,
			isParentTreasuryEnabled)
		p.isDisconnect = true
		p.decidedByIdx = decidedByIdx
		p.assertRegularInputs()
		p.assertRegularOutputs()
	}

	a.assertRegularInputs()
	a.assertStakeInputs()
	a.assertRegularOutputs()
	a.assertStakeOutputs()
}

// removeSBSSViolations updates the view to mark the outputs that older
// consensus rules allowed stake transactions to spend as spent so they are
// removed once the block has been disconnected.
func (view *UtxoViewpoint) removeSBSSViolations(params *chaincfg.Params,
	block *dcrutil.Block) {

	// Nothing to do for blocks that do not have a violation.
	height := block.Height()
	violationHash := sbssViolationHash(params, height)
	if violationHash == nil {
		return
	}

	for _, tx := range block.Transactions() {
		if *tx.Hash() != *violationHash {
			continue
		}

		out := wire.OutPoint{Hash: *violationHash, Index: 0,
			Tree: wire.TxTreeRegular}
		entry := view.entries[out]
		if entry == nil {
			panicf("SBS spend violation output %v for block %v (height %v) "+
				"is missing from the view after disconnecting it", out,
				block.Hash(), block.Height())
		}

		entry.Spend()
		return
	}
}

// disconnectBlock updates the view by disconnecting all transactions in both
// the regular and stake trees of the passed block, in the case the block
// disapproves the parent block, reconnecting all of the transactions in the
// regular tree of the previous block, and setting the best hash for the view to
// the parent block.
//
// Connecting a transaction entails marking all utxos it spends as spent, and
// adding all of the new utxos created by it.
//
// Disconnecting a transaction entails removing the utxos created by it and
// restoring the outputs spent by it with the help of the provided spent txo
// information.
//
// Note that, unlike block connection, the spent transaction output (stxo)
// information is required and failure to provide it will result in an assertion
// panic.
func (view *UtxoViewpoint) disconnectBlock(params *chaincfg.Params,
	block, parent *dcrutil.Block, stxos []spentTxOut, isTreasuryEnabled,
	isParentTreasuryEnabled bool) error {

	// Sanity check the correct number of stxos are provided.
	if len(stxos) != countSpentOutputs(block) {
		panicf("provided %v stxos for block %v (height %v) which spends %v "+
			"outputs", len(stxos), block.Hash(), block.MsgBlock().Header.Height,
			countSpentOutputs(block))
	}

	// Load all of the utxos referenced by the inputs for all transactions in
	// the block that are not already in the utxo view from the backing store.
	err := view.fetchInputUtxos(block, isTreasuryEnabled)
	if err != nil {
		return err
	}

	// Disconnect all of the transactions in both the regular and stake trees of
	// the block.  Notice that the regular tree is disconnected before the stake
	// tree since that is the reverse of how they are connected.
	err = view.disconnectRegularTransactions(block, stxos, isTreasuryEnabled)
	if err != nil {
		return err
	}
	err = view.disconnectStakeTransactions(block, stxos, isTreasuryEnabled)
	if err != nil {
		return err
	}
	view.removeSBSSViolations(params, block)

	// Reconnect the transactions in the regular tree of the parent block if the
	// block that is being disconnected disapproves it.
	if !headerApprovesParent(&block.MsgBlock().Header) {
		// Load all of the utxos referenced by the inputs for all transactions
		// in the regular tree of the parent block that are not already in the
		// utxo view from the backing store.
		err := view.fetchRegularInputUtxos(parent)
		if err != nil {
			return err
		}

		view.connectRegularTransactions(parent, nil, isParentTreasuryEnabled)
	}

	// Update the best hash for view to include this block since all of its
	// transactions have been connected.
	view.SetBestHash(&block.MsgBlock().Header.PrevBlock)
	return nil
}

// assertBlockDisconnected panics if the utxo view is not consistent
// with the completed transition that disconnects the passed block.
//
// In particular, all spendable outputs created by the block must be spent and
// all inputs spent by the block must be restored with the details from their
// input witnesses, with an exception for historical SBSS violations.  When the
// block disapproves its parent, the regular tree of the parent is reconnected
// as part of the transition, so it has the same assertions applied as
// connecting a block and takes precedence over the block for any outpoint it
// spends or creates.
//
// This function must only be used to assert internal invariants for a fully
// validated block that has been disconnected from the view.
func (view *UtxoViewpoint) assertBlockDisconnected(params *chaincfg.Params,
	block, parent *dcrutil.Block, isTreasuryEnabled,
	isParentTreasuryEnabled bool) {

	a := makeBlockUtxoViewAsserter(view, params, block, isTreasuryEnabled)
	a.isDisconnect = true
	if !headerApprovesParent(&block.MsgBlock().Header) {
		p := makeBlockUtxoViewAsserter(view, params, parent,
			isParentTreasuryEnabled)
		p.assertRegularInputs()
		p.assertRegularOutputs()

		// The final state of outpoints is decided by the parent when
		// disconnecting a block that disapproves its parent.
		a.decidedByIdx = p.outpointIdx
	}
	a.assertRegularInputs()
	a.assertStakeInputs()
	a.assertRegularOutputs()
	a.assertStakeOutputs()
}

// Entries returns the underlying map that stores of all the utxo entries.
func (view *UtxoViewpoint) Entries() map[wire.OutPoint]*UtxoEntry {
	return view.entries
}

// ViewFilteredSet represents a set of utxos to fetch from the cache/backend
// that are not already in a view.
type ViewFilteredSet map[wire.OutPoint]struct{}

// add conditionally adds the provided outpoint to the set if it does not
// already exist in the provided view.
func (set ViewFilteredSet) add(view *UtxoViewpoint, outpoint *wire.OutPoint) {
	if _, ok := view.entries[*outpoint]; !ok {
		set[*outpoint] = struct{}{}
	}
}

// fetchUtxosMain fetches unspent transaction output data about the provided
// set of outpoints from the point of view of the main chain tip at the time of
// the call.
//
// Upon completion of this function, the view will contain an entry for each
// requested outpoint.  Spent outputs, or those which otherwise don't exist,
// will result in a nil entry in the view.
func (view *UtxoViewpoint) fetchUtxosMain(filteredSet ViewFilteredSet) error {
	// Nothing to do if there are no requested outputs.
	if len(filteredSet) == 0 {
		return nil
	}

	return view.cache.FetchEntries(filteredSet, view)
}

// hasAnyRegularTxOut returns whether any of the outputs of the provided
// transaction already exist in the view for the regular transaction tree.
func (view *UtxoViewpoint) hasAnyRegularTxOut(tx *dcrutil.Tx) bool {
	outpoint := wire.OutPoint{Hash: *tx.Hash(), Tree: wire.TxTreeRegular}
	for txOutIdx := range tx.MsgTx().TxOut {
		outpoint.Index = uint32(txOutIdx)
		entry := view.LookupEntry(outpoint)
		if entry != nil {
			return true
		}
	}
	return false
}

// neededRegularInputUtxos returns the set of outputs referenced by inputs of
// transactions in the regular tree of the provided block that are not created
// by an earlier transaction in that same tree and are not already in the view
// and thus need to be fetched from the backing store.
//
// It also populates [UtxoViewpoint.zeroConfOuts] with outputs created by
// earlier transactions in the regular tree and spent by later transactions in
// that same tree that are eligible to bypass cache updates when spent.
// Eligibility is determined based on what is already in the view at the time of
// invocation.  [UtxoViewpoint.zeroConfOuts] must be consumed by connecting or
// disconnecting the regular tree of the same block before any further fetches.
func (view *UtxoViewpoint) neededRegularInputUtxos(block *dcrutil.Block) ViewFilteredSet {
	// Build a map of in-flight transactions because some of the inputs in the
	// regular transaction tree of this block could be referencing other
	// transactions earlier in the block which are not yet in the chain.
	regularTxns := block.Transactions()
	txIdxs := make(map[chainhash.Hash]int, len(regularTxns))
	for i, tx := range regularTxns {
		txIdxs[*tx.Hash()] = i
	}

	// Loop through all of the inputs of the transactions in the regular
	// transaction tree (except for the coinbase which has no inputs) to
	// determine which outputs are needed and determine outputs that are
	// eligible for zero confirmation cache bypass.
	var zeroConfEligible map[chainhash.Hash]bool
	var zeroConfOuts map[wire.OutPoint]struct{}
	filteredSet := make(ViewFilteredSet)
	for i, tx := range regularTxns[1:] {
		for _, txIn := range tx.MsgTx().TxIn {
			// It is acceptable for a transaction input in the regular tree to
			// spend the output of another transaction in the regular tree of
			// this block only if the transaction comes before the current one
			// in this block.  Outputs of earlier transactions are intentionally
			// not added to the view here.  They will either be added when the
			// transactions are connected or when reconstructing entries from
			// the spent txos for disconnects and disapprovals.
			//
			// NOTE: The >= is correct here because i is one less than the
			// actual position of the transaction within the block due to
			// skipping the coinbase.
			prevOut := &txIn.PreviousOutPoint
			inFlightIdx, ok := txIdxs[prevOut.Hash]
			if ok && prevOut.Tree == wire.TxTreeRegular && i >= inFlightIdx {
				// Determine zero confirmation cache bypass eligibility.
				//
				// In order to avoid committing zero conf spends to the utxo
				// cache, they must only exist in the view which is only
				// guaranteed for outputs that are newly created by the
				// transaction.  The eligibility result is memoized since later
				// transactions might spend multiple outputs from the same
				// transaction.
				originTx := regularTxns[inFlightIdx]
				isZeroConfEligible, ok := zeroConfEligible[prevOut.Hash]
				if !ok {
					isZeroConfEligible = !view.hasAnyRegularTxOut(originTx)
					if zeroConfEligible == nil {
						zeroConfEligible = make(map[chainhash.Hash]bool)
					}
					zeroConfEligible[prevOut.Hash] = isZeroConfEligible
				}
				if isZeroConfEligible {
					if zeroConfOuts == nil {
						zeroConfOuts = make(map[wire.OutPoint]struct{})
					}
					zeroConfOuts[*prevOut] = struct{}{}
				}

				continue
			}

			// Only request entries that are not already in the view from the
			// backing store.
			filteredSet.add(view, &txIn.PreviousOutPoint)
		}
	}

	view.zeroConfOuts = zeroConfOuts
	return filteredSet
}

// fetchRegularInputUtxos loads utxo details about the inputs spent by the
// transactions in the regular tree of the given block into the view from the
// backing store as needed.
//
// It also replaces [UtxoViewpoint.zeroConfOuts] with the outputs that are
// eligible to bypass cache updates when spent.  Eligibility is determined based
// on what is already in the view at the time of invocation, so any entries that
// already exist must be added first.  The set must be consumed by connecting or
// disconnecting the regular tree of the same block before any further fetches.
func (view *UtxoViewpoint) fetchRegularInputUtxos(block *dcrutil.Block) error {
	// Fetch any inputs that are not already in the view from the backing store.
	filteredSet := view.neededRegularInputUtxos(block)
	return view.fetchUtxosMain(filteredSet)
}

// fetchInputUtxos loads utxo details about the inputs spent by the transactions
// in both the regular and stake trees of the given block into the view from the
// backing store as needed.
//
// For the regular tree, [UtxoViewpoint.zeroConfOuts] is replaced with the
// outputs eligible to bypass cache updates when spent.  See
// [UtxoViewpoint.fetchRegularInputUtxos] for the requirements this imposes on
// callers.
//
// Since the stake tree is not allowed to spend outputs created earlier in the
// same block, all of its inputs are loaded from the backing store unless they
// are already in the view, such as the historical SBSS violations that callers
// must add with [UtxoViewpoint.addSBSSViolations] before invoking this method
// so they already exist when determining eligibility.
func (view *UtxoViewpoint) fetchInputUtxos(block *dcrutil.Block,
	isTreasuryEnabled bool) error {

	// Determine which inputs are not already in the view and thus need to be
	// fetched from the backing store.
	filteredSet := view.neededRegularInputUtxos(block)

	// Loop through all of the inputs of the transaction in the stake tree and
	// add those that aren't already known to the set of what is needed.
	//
	// Note that, unlike in the regular transaction tree, transactions in the
	// stake tree are not allowed to spend outputs of transactions earlier in
	// the block.  This applies to both transactions earlier in the stake tree
	// as well as those in the regular tree.
	for txIdx, stx := range block.STransactions() {
		// Ignore treasurybases and treasury spends since they have no inputs.
		msgTx := stx.MsgTx()
		shouldBeTreasuryBase := isTreasuryEnabled && txIdx == 0
		if shouldBeTreasuryBase && stake.IsTreasuryBase(msgTx) {
			continue
		}
		isTreasurySpend := isTreasuryEnabled && stake.IsTSpend(msgTx)
		if isTreasurySpend {
			continue
		}

		isVote := stake.IsSSGen(msgTx)
		for txInIdx, txIn := range msgTx.TxIn {
			// Ignore stakebase since it has no input.
			if isVote && txInIdx == 0 {
				continue
			}

			// Only request entries that are not already in the view from the
			// backing store.
			filteredSet.add(view, &txIn.PreviousOutPoint)
		}
	}

	// Request the input utxos from the backing store.
	return view.fetchUtxosMain(filteredSet)
}

// clone returns a deep copy of the view.
func (view *UtxoViewpoint) clone() *UtxoViewpoint {
	clonedView := &UtxoViewpoint{
		cache:    view.cache,
		entries:  make(map[wire.OutPoint]*UtxoEntry),
		bestHash: view.bestHash,
	}

	for outpoint, entry := range view.entries {
		clonedView.entries[outpoint] = entry.Clone()
	}

	return clonedView
}

// NewUtxoViewpoint returns a new empty unspent transaction output view.
func NewUtxoViewpoint(cache UtxoCacher) *UtxoViewpoint {
	return &UtxoViewpoint{
		cache:   cache,
		entries: make(map[wire.OutPoint]*UtxoEntry),
	}
}

// FetchUtxoView loads unspent transaction outputs for the inputs referenced by
// the passed transaction from the point of view of the main chain tip while
// taking into account whether or not the transactions in the regular tree of
// the current tip block should be included or not depending on the provided
// flag.  It also attempts to fetch the utxos for the outputs of the transaction
// itself so the returned view can be examined for duplicate transactions.
//
// This function is safe for concurrent access however the returned view is NOT.
func (b *BlockChain) FetchUtxoView(tx *dcrutil.Tx, includeRegularTxns bool) (*UtxoViewpoint, error) {
	b.chainLock.Lock()
	defer b.chainLock.Unlock()

	// The genesis block does not have any spendable transactions, so there
	// can't possibly be any details about it.  This is also necessary
	// because the code below requires the parent block and the genesis
	// block doesn't have one.
	tip := b.bestChain.Tip()
	view := NewUtxoViewpoint(b.utxoCache)
	view.SetBestHash(&tip.hash)
	if tip.height == 0 {
		return view, nil
	}

	// Disconnect the transactions in the regular tree of the tip block if the
	// caller requests it.  In order to avoid the overhead of repeated lookups,
	// only create a view with the changes once and cache it.
	if !includeRegularTxns {
		b.disapprovedViewLock.Lock()
		if b.disapprovedView == nil || *b.disapprovedView.BestHash() !=
			tip.hash {

			// Grab the current tip block.
			tipBlock, err := b.fetchMainChainBlockByNode(tip)
			if err != nil {
				b.disapprovedViewLock.Unlock()
				return nil, err
			}

			// Disconnect the transactions in the regular tree of the tip block.
			isTipTreasuryEnabled, err := b.isTreasuryAgendaActive(tip.parent)
			if err != nil {
				b.disapprovedViewLock.Unlock()
				return nil, err
			}
			err = view.disconnectDisapprovedBlock(b.db, tipBlock,
				isTipTreasuryEnabled)
			if err != nil {
				b.disapprovedViewLock.Unlock()
				return nil, err
			}

			// Clone the view so the caller can safely mutate it.
			b.disapprovedView = view.clone()
		} else {
			// Clone the view so the caller can safely mutate it.
			view = b.disapprovedView.clone()
		}
		b.disapprovedViewLock.Unlock()
	}

	// Create a set of needed transactions based on those referenced by the
	// inputs of the passed transaction.  Also, add the outputs of the
	// transaction as a way for the caller to detect duplicates that are not
	// fully spent.
	filteredSet := make(ViewFilteredSet)
	msgTx := tx.MsgTx()
	txType := stake.DetermineTxType(msgTx)
	tree := wire.TxTreeRegular
	if txType != stake.TxTypeRegular {
		tree = wire.TxTreeStake
	}
	outpoint := wire.OutPoint{Hash: *tx.Hash(), Tree: tree}
	for txOutIdx := range msgTx.TxOut {
		outpoint.Index = uint32(txOutIdx)
		filteredSet.add(view, &outpoint)
	}

	// Determine if the treasury agenda is active for the block after the tip.
	isTreasuryEnabled, err := b.isTreasuryAgendaActive(tip)
	if err != nil {
		return nil, err
	}

	// Ignore coinbases, treasurybases, and treasury spends since none of them
	// have any inputs.
	isCoinBase := standalone.IsCoinBaseTx(msgTx, isTreasuryEnabled)
	isTreasuryBase := txType == stake.TxTypeTreasuryBase
	isTreasurySpend := txType == stake.TxTypeTSpend
	if !isCoinBase && !isTreasuryBase && !isTreasurySpend {
		isVote := txType == stake.TxTypeSSGen
		for txInIdx, txIn := range msgTx.TxIn {
			// Ignore stakebase since it has no input.
			if isVote && txInIdx == 0 {
				continue
			}

			filteredSet.add(view, &txIn.PreviousOutPoint)
		}
	}

	err = view.fetchUtxosMain(filteredSet)
	return view, err
}
