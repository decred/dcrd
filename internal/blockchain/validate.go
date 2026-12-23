// Copyright (c) 2013-2016 The btcsuite developers
// Copyright (c) 2015-2026 The Decred developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/decred/dcrd/blockchain/stake/v5"
	"github.com/decred/dcrd/blockchain/standalone/v2"
	"github.com/decred/dcrd/chaincfg/chainhash"
	"github.com/decred/dcrd/chaincfg/v3"
	"github.com/decred/dcrd/database/v3"
	"github.com/decred/dcrd/dcrutil/v4"
	"github.com/decred/dcrd/gcs/v4/blockcf2"
	"github.com/decred/dcrd/txscript/v4"
	"github.com/decred/dcrd/wire"
)

const (
	// MaxSigOpsPerBlock is the maximum number of signature operations
	// allowed for a block.  This really should be based upon the max
	// allowed block size for a network and any votes that might change it,
	// however, since it was not updated to be based upon it before
	// release, it will require a hard fork and associated vote agenda to
	// change it.  The original max block size for the protocol was 1MiB,
	// so that is what this is based on.
	MaxSigOpsPerBlock = 1000000 / 200

	// MaxTimeOffsetSeconds is the maximum number of seconds a block time
	// is allowed to be ahead of the current time.  This is currently 2
	// hours.
	MaxTimeOffsetSeconds = 2 * 60 * 60

	// MinCoinbaseScriptLen is the minimum length a coinbase script can be.
	MinCoinbaseScriptLen = 2

	// MaxCoinbaseScriptLen is the maximum length a coinbase script can be.
	MaxCoinbaseScriptLen = 100

	// maxUniqueCoinbaseNullDataSize is the maximum number of bytes allowed
	// in the pushed data output of the coinbase output that is used to
	// ensure the coinbase has a unique hash.
	maxUniqueCoinbaseNullDataSize = 256

	// medianTimeBlocks is the number of previous blocks which should be
	// used to calculate the median time used to validate block timestamps.
	medianTimeBlocks = 11

	// earlyVoteBitsValue is the only value of VoteBits allowed in a block
	// header before stake validation height.
	earlyVoteBitsValue = 0x0001

	// maxRevocationsPerBlock is the maximum number of revocations that are
	// allowed per block.
	maxRevocationsPerBlock = 255

	// MaxTAddsPerBlock is the maximum number of treasury add txs that are
	// allowed per block.
	MaxTAddsPerBlock = 20

	// A ticket commitment output is an OP_RETURN script with a 30-byte data
	// push that consists of a 20-byte hash for the payment hash, 8 bytes
	// for the amount to commit to (with the upper bit flag set to indicate
	// the hash is for a pay-to-script-hash address, otherwise the hash is a
	// pay-to-pubkey-hash), and 2 bytes for the fee limits.  Thus, 1 byte
	// for the OP_RETURN + 1 byte for the data push + 20 bytes for the
	// payment hash means the encoded amount is at offset 22.  Then, 8 bytes
	// for the amount means the encoded fee limits are at offset 30.
	commitHashStartIdx     = 2
	commitHashEndIdx       = commitHashStartIdx + 20
	commitAmountStartIdx   = commitHashEndIdx
	commitAmountEndIdx     = commitAmountStartIdx + 8
	commitFeeLimitStartIdx = commitAmountEndIdx
	commitFeeLimitEndIdx   = commitFeeLimitStartIdx + 2

	// commitP2SHFlag specifies the bitmask to apply to an amount decoded from
	// a ticket commitment in order to determine if it is a pay-to-script-hash
	// commitment.  The value is derived from the fact it is encoded as the most
	// significant bit in the amount.
	commitP2SHFlag = uint64(1 << 63)

	// submissionOutputIdx is the index of the stake submission output of a
	// ticket transaction.
	submissionOutputIdx = 0

	// checkForDuplicateHashes checks for duplicate hashes when validating
	// blocks.  Because of the rule inserting the height into the second (nonce)
	// txOut, there should never be a duplicate transaction hash that overwrites
	// another. However, because there is a 1 in 2^128 chance of a collision,
	// the paranoid user may wish to turn this feature on.
	checkForDuplicateHashes = false

	// testNet3MaxDiffActivationHeight is the height that enforcement of the
	// maximum difficulty rules starts.
	testNet3MaxDiffActivationHeight = 962928
)

// mustParseHash converts the passed big-endian hex string into a
// chainhash.Hash and will panic if there is an error.  It only differs from the
// one available in chainhash in that it will panic so errors in the source code
// be detected.  It will only (and must only) be called with hard-coded, and
// therefore known good, hashes.
func mustParseHash(s string) *chainhash.Hash {
	hash, err := chainhash.NewHashFromStr(s)
	if err != nil {
		panic("invalid hash in source file: " + s)
	}
	return hash
}

var (
	// zeroHash is the zero value for a chainhash.Hash and is defined as a
	// package level variable to avoid the need to create a new instance
	// every time a check is needed.
	zeroHash = &chainhash.Hash{}

	// earlyFinalState is the only value of the final state allowed in a
	// block header before stake validation height.
	earlyFinalState = [6]byte{0x00}

	// The following blocks violate DCP0005 as they were submitted with an old
	// version after the majority of the network had upgraded.  See
	// isDCP0005Violation for more details.  They are defined as package level
	// variables to avoid the need to create new instances every time a check is
	// needed.
	block413762Hash = mustParseHash("00000000000000002086ed61f62a546f3bfa8f3e567b003f097efa982008c47b")
	block414036Hash = mustParseHash("0000000000000000194fa59310b9e988ecb23de0c716d6e8f1b2aa31d9592387")
	block424011Hash = mustParseHash("0000000000000000317fc6c7a8a6578be7dfa9c96eb81d620050a3732b02d572")
	block428809Hash = mustParseHash("00000000000000003147798ccffcecaa420fb1c7934d8f4e33809a871ee34aaa")
	block430191Hash = mustParseHash("00000000000000002127ad6d4cb30cc16f6344589b417e42650388bb0690a88e")

	// block962928Hash is the hash of the checkpoint used to activate maximum
	// difficulty semantics on the version 3 test network.
	block962928Hash = mustParseHash("0000004fd1b267fd39111d456ff557137824538e6f6776168600e56002e23b93")

	// sbssViolations are utxos on the main network that were valid under old
	// consensus rules but are no longer valid.  However, they are now part of
	// the historical main chain and therefore must be allowed to prevent them
	// from being rejected during initial sync.
	sbssViolations = map[int64]*chainhash.Hash{
		1106817: mustParseHash("0875ecdc5f12c8aa6ee0d54331fd5b5e786639882a3adb09882de5e3b939613b"),
		1106831: mustParseHash("714e71358937cd33480fd2900853d43ea3440ca67b38bacdfeaeb0c37c80ee27"),
		1106837: mustParseHash("aeba09a4efa334e3c13e68f27f40bd37cda7643c263f88d69f38a33c2cdacd18"),
		1106854: mustParseHash("17228266d9d6dd7084aa2e479319aca6d755c2a9d2dbb3cf28c8151470c7a439"),
		1106860: mustParseHash("20d6d3ed1b609f03969474dca1f452c25e035766457dfd58061f9b9270fc4e6d"),
		1107195: mustParseHash("5d2e1898fe0c631cb795b1906fb3cf8d9772f1826be8dea64dd3ab85ac0ab2d3"),
	}

	// sbssViolationsTestnet3 are utxos on the version 3 testnet that were valid
	// under old consensus rules but are no longer valid.  However, they are now
	// part of the historical main chain and therefore must be allowed to
	// prevent them from being rejected during initial sync.
	sbssViolationsTestnet3 = map[int64]*chainhash.Hash{
		1980161: mustParseHash("451b6eed1a777bc5bbb5c1dbe10a9e444cbeb7d863adb75fc6b7a676b3dcbb58"),
	}
)

// voteBitsApproveParent returns whether or not the passed vote bits indicate
// the regular transaction tree of the parent block should be considered valid.
func voteBitsApproveParent(voteBits uint16) bool {
	return dcrutil.IsFlagSet16(voteBits, dcrutil.BlockValid)
}

// headerApprovesParent returns whether or not the vote bits in the passed
// header indicate the regular transaction tree of the parent block should be
// considered valid.
func headerApprovesParent(header *wire.BlockHeader) bool {
	return voteBitsApproveParent(header.VoteBits)
}

// isNullOutpoint determines whether or not a previous transaction output point
// is set.
func isNullOutpoint(outpoint *wire.OutPoint) bool {
	if outpoint.Index == math.MaxUint32 &&
		outpoint.Hash.IsEqual(zeroHash) &&
		outpoint.Tree == wire.TxTreeRegular {
		return true
	}
	return false
}

// isNullFraudProof determines whether or not a previous transaction fraud
// proof is set.
func isNullFraudProof(txIn *wire.TxIn) bool {
	switch {
	case txIn.BlockHeight != wire.NullBlockHeight:
		return false
	case txIn.BlockIndex != wire.NullBlockIndex:
		return false
	}

	return true
}

// IsExpiredTx returns where or not the passed transaction is expired according
// to the given block height.
//
// This function only differs from IsExpired in that it works with a raw wire
// transaction as opposed to a higher level util transaction.
func IsExpiredTx(tx *wire.MsgTx, blockHeight int64) bool {
	expiry := tx.Expiry
	return expiry != wire.NoExpiryValue && blockHeight >= int64(expiry)
}

// IsExpired returns where or not the passed transaction is expired according to
// the given block height.
//
// This function only differs from IsExpiredTx in that it works with a higher
// level util transaction as opposed to a raw wire transaction.
func IsExpired(tx *dcrutil.Tx, blockHeight int64) bool {
	return IsExpiredTx(tx.MsgTx(), blockHeight)
}

// SequenceLockActive determines if all of the inputs to a given transaction
// have achieved a relative age that surpasses the requirements specified by
// their respective sequence locks as calculated by CalcSequenceLock.  A single
// sequence lock is sufficient because the calculated lock selects the minimum
// required time and block height from all of the non-disabled inputs after
// which the transaction can be included.
func SequenceLockActive(lock *SequenceLock, blockHeight int64, medianTime time.Time) bool {
	// The transaction is not yet mature if it has not yet reached the
	// required minimum time and block height according to its sequence
	// locks.
	if blockHeight <= lock.MinHeight || medianTime.Unix() <= lock.MinTime {
		return false
	}

	return true
}

// IsFinalizedTransaction determines whether or not a transaction is finalized.
func IsFinalizedTransaction(tx *dcrutil.Tx, blockHeight int64, blockTime time.Time) bool {
	// Lock time of zero means the transaction is finalized.
	msgTx := tx.MsgTx()
	lockTime := msgTx.LockTime
	if lockTime == 0 {
		return true
	}

	// The lock time field of a transaction is either a block height at
	// which the transaction is finalized or a timestamp depending on if the
	// value is before the txscript.LockTimeThreshold.  When it is under the
	// threshold it is a block height.
	var blockTimeOrHeight int64
	if lockTime < txscript.LockTimeThreshold {
		blockTimeOrHeight = blockHeight
	} else {
		blockTimeOrHeight = blockTime.Unix()
	}
	if int64(lockTime) < blockTimeOrHeight {
		return true
	}

	// At this point, the transaction's lock time hasn't occurred yet, but
	// the transaction might still be finalized if the sequence number
	// for all transaction inputs is maxed out.
	for _, txIn := range msgTx.TxIn {
		if txIn.Sequence != math.MaxUint32 {
			return false
		}
	}
	return true
}

// AgendaFlags is a bitmask defining additional agendas to consider as active
// when checking transactions.  This can be useful for callers who are able to
// accurately determine what agendas are active or otherwise desire any
// additional validation checks associated with a given agenda being active.
type AgendaFlags uint32

const (
	// AFTreasuryEnabled may be set to indicate that the treasury agenda should
	// be considered as active when checking a transaction so that any
	// additional checks which depend on the agenda being active are applied.
	AFTreasuryEnabled AgendaFlags = 1 << iota

	// AFExplicitVerUpgrades may be set to indicate that the explicit version
	// upgrades agenda should be considered as active when checking a
	// transaction so that any additional checks which depend on the agenda
	// being active are applied.
	AFExplicitVerUpgrades

	// AFAutoRevocationsEnabled may be set to indicate that the automatic ticket
	// revocations agenda should be considered as active when checking a
	// transaction so that any additional checks which depend on the agenda
	// being active are applied.
	AFAutoRevocationsEnabled

	// AFSubsidySplitEnabled may be set to indicate that the modified subsidy
	// split agenda defined in DCP00010 should be considered as active when
	// checking a transaction so that any additional checks which depend on the
	// agenda being active are applied.
	AFSubsidySplitEnabled

	// AFSubsidySplitR2Enabled may be set to indicate that the modified subsidy
	// split agenda defined in DCP00012 should be considered as active when
	// checking a transaction so that any additional checks which depend on the
	// agenda being active are applied.
	AFSubsidySplitR2Enabled

	// AFNone is a convenience value to specifically indicate no flags.
	AFNone AgendaFlags = 0
)

// IsTreasuryEnabled returns whether the flags indicate that the treasury agenda
// is enabled.
func (flags AgendaFlags) IsTreasuryEnabled() bool {
	return flags&AFTreasuryEnabled == AFTreasuryEnabled
}

// IsExplicitVerUpgradesEnabled returns whether the flags indicate that the
// explicit version upgrades agenda is enabled.
func (flags AgendaFlags) IsExplicitVerUpgradesEnabled() bool {
	return flags&AFExplicitVerUpgrades == AFExplicitVerUpgrades
}

// IsAutoRevocationsEnabled returns whether the flags indicate that the
// automatic ticket revocations agenda is enabled.
func (flags AgendaFlags) IsAutoRevocationsEnabled() bool {
	return flags&AFAutoRevocationsEnabled == AFAutoRevocationsEnabled
}

// IsSubsidySplitEnabled returns whether the flags indicate that the modified
// subsidy split agenda defined in DCP0010 is enabled.
func (flags AgendaFlags) IsSubsidySplitEnabled() bool {
	return flags&AFSubsidySplitEnabled == AFSubsidySplitEnabled
}

// IsSubsidySplitR2Enabled returns whether the flags indicate that the modified
// subsidy split agenda defined in DCP0012 is enabled.
func (flags AgendaFlags) IsSubsidySplitR2Enabled() bool {
	return flags&AFSubsidySplitR2Enabled == AFSubsidySplitR2Enabled
}

// determineCheckTxFlags returns the flags to use when checking transactions
// based on the agendas that are active as of the block AFTER the given node.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) determineCheckTxFlags(prevNode *blockNode) (AgendaFlags, error) {
	// Determine if the treasury agenda is active as of the block being checked.
	isTreasuryEnabled, err := b.isTreasuryAgendaActive(prevNode)
	if err != nil {
		return 0, err
	}

	// Determine if the explicit version upgrades agenda is active as of the
	// block being checked.
	explicitUpgradesActive, err := b.isExplicitVerUpgradesAgendaActive(prevNode)
	if err != nil {
		return 0, err
	}

	// Determine if the automatic ticket revocations agenda is active as of the
	// block being checked.
	isAutoRevocationsEnabled, err := b.isAutoRevocationsAgendaActive(prevNode)
	if err != nil {
		return 0, err
	}

	// Determine if the modified subsidy split agenda is active as of the block
	// being checked.
	isSubsidySplitEnabled, err := b.isSubsidySplitAgendaActive(prevNode)
	if err != nil {
		return 0, err
	}

	// Determine if the modified subsidy split round 2 agenda is active as of
	// the block being checked.
	isSubsidySplitR2Enabled, err := b.isSubsidySplitR2AgendaActive(prevNode)
	if err != nil {
		return 0, err
	}

	// Create and return agenda flags for checking transactions based on which
	// ones are active as of the block being checked.
	checkTxFlags := AFNone
	if isTreasuryEnabled {
		checkTxFlags |= AFTreasuryEnabled
	}
	if explicitUpgradesActive {
		checkTxFlags |= AFExplicitVerUpgrades
	}
	if isAutoRevocationsEnabled {
		checkTxFlags |= AFAutoRevocationsEnabled
	}
	if isSubsidySplitEnabled {
		checkTxFlags |= AFSubsidySplitEnabled
	}
	if isSubsidySplitR2Enabled {
		checkTxFlags |= AFSubsidySplitR2Enabled
	}
	return checkTxFlags, nil
}

// checkTransactionContext performs several validation checks on the transaction
// which depend on having the full block data for all of its ancestors
// available, most likely because the checks depend on whether or not an agenda
// is active, because that involves tallying the result of votes that are part
// of the block data.
//
// The flags may be used to specify which agendas should be considered as active
// in order to change how the validation rules are applied accordingly.
func checkTransactionContext(tx *wire.MsgTx, params *chaincfg.Params, flags AgendaFlags) error {
	// Determine active agendas based on flags.
	isTreasuryEnabled := flags.IsTreasuryEnabled()
	explicitUpgradesActive := flags.IsExplicitVerUpgradesEnabled()
	isAutoRevocationsEnabled := flags.IsAutoRevocationsEnabled()

	// Reject transaction versions greater than the highest currently supported
	// version.  Any future consensus changes that result in hard-forking
	// changes to transactions (aka those that are not backwards compatible) are
	// expected to only be applied to a new transaction version and to update
	// this code accordingly so that the newer transaction version can be used
	// as a guaranteed proxy for an agenda having passed and become active.
	//
	// Note that prior to the explicit version upgrades agenda, transaction
	// versions are allowed to go up to a max uint16, so fall back to that value
	// accordingly.
	maxAllowedTxVer := ^uint16(0)
	switch {
	case explicitUpgradesActive:
		maxAllowedTxVer = 3
	}
	if tx.Version > maxAllowedTxVer {
		str := fmt.Sprintf("transaction version %d is greater than the max "+
			"allowed version %d)", tx.Version, maxAllowedTxVer)
		return ruleError(ErrTxVersionTooHigh, str)
	}

	// Determine type.
	var isCoinBase, isVote, isTicket, isRevocation bool
	var isTreasuryBase, isTreasuryAdd, isTreasurySpend bool
	switch stake.DetermineTxType(tx) {
	case stake.TxTypeSSGen:
		isVote = true
	case stake.TxTypeSStx:
		isTicket = true
	case stake.TxTypeSSRtx:
		isRevocation = true
	case stake.TxTypeTreasuryBase:
		isTreasuryBase = true
	case stake.TxTypeTAdd:
		isTreasuryAdd = true
	case stake.TxTypeTSpend:
		isTreasurySpend = true
	default:
		// Determine if we are dealing with a coinbase.
		isCoinBase = standalone.IsCoinBaseTx(tx, isTreasuryEnabled)
	}

	switch {
	case isVote:
		// Check script length of stake base signature.
		slen := len(tx.TxIn[0].SignatureScript)
		if slen < MinCoinbaseScriptLen || slen > MaxCoinbaseScriptLen {
			str := fmt.Sprintf("stakebase transaction script length of %d is "+
				"out of range (min: %d, max: %d)", slen, MinCoinbaseScriptLen,
				MaxCoinbaseScriptLen)
			return ruleError(ErrBadStakebaseScriptLen, str)
		}

		// The script must be set to the one specified by the network.
		if !bytes.Equal(tx.TxIn[0].SignatureScript, params.StakeBaseSigScript) {
			str := fmt.Sprintf("stakebase transaction signature script was "+
				"set to disallowed value (got %x, want %x)",
				tx.TxIn[0].SignatureScript, params.StakeBaseSigScript)
			return ruleError(ErrBadStakebaseScrVal, str)
		}

		// The referenced ticket in a vote must not be null.
		ticketHash := &tx.TxIn[1].PreviousOutPoint
		if isNullOutpoint(ticketHash) {
			const str = "vote ticket input refers to null previous output"
			return ruleError(ErrBadTxInput, str)
		}

	case isRevocation:
		// Revocation transactions MUST be version 2 if the automatic ticket
		// revocations agenda is active.
		if isAutoRevocationsEnabled &&
			tx.Version != stake.TxVersionAutoRevocations {

			str := fmt.Sprintf("revocation transaction version is %d instead "+
				"of %d", tx.Version, stake.TxVersionAutoRevocations)
			return ruleError(ErrInvalidRevocationTxVersion, str)
		}

		// The referenced ticket in a revocation must not be null.
		ticketHash := &tx.TxIn[0].PreviousOutPoint
		if isNullOutpoint(ticketHash) {
			const str = "revocation ticket input refers to null previous output"
			return ruleError(ErrBadTxInput, str)
		}

	case isCoinBase:
		// The referenced outpoint must be null.
		if !isNullOutpoint(&tx.TxIn[0].PreviousOutPoint) {
			str := "coinbase transaction does not have a null outpoint"
			return ruleError(ErrBadCoinbaseOutpoint, str)
		}

		// The fraud proof must also be null.
		if !isNullFraudProof(tx.TxIn[0]) {
			str := "coinbase transaction fraud proof is non-null"
			return ruleError(ErrBadCoinbaseFraudProof, str)
		}

		slen := len(tx.TxIn[0].SignatureScript)
		if slen < MinCoinbaseScriptLen || slen > MaxCoinbaseScriptLen {
			str := fmt.Sprintf("coinbase transaction script length of %d is "+
				"out of range (min: %d, max: %d)", slen, MinCoinbaseScriptLen,
				MaxCoinbaseScriptLen)
			return ruleError(ErrBadCoinbaseScriptLen, str)
		}

	case isTreasuryBase:
		// The referenced outpoint must be null.
		if !isNullOutpoint(&tx.TxIn[0].PreviousOutPoint) {
			str := "treasurybase transaction does not have a null outpoint"
			return ruleError(ErrBadTreasurybaseOutpoint, str)
		}

		// The fraud proof must also be null.
		if !isNullFraudProof(tx.TxIn[0]) {
			str := "treasurybase transaction fraud proof is non-null"
			return ruleError(ErrBadTreasurybaseFraudProof, str)
		}

		// SignatureScript length must be zero.
		slen := len(tx.TxIn[0].SignatureScript)
		if slen != 0 {
			str := fmt.Sprintf("treasurybase transaction script length is not "+
				"zero: %v", slen)
			return ruleError(ErrBadTreasurybaseScriptLen, str)
		}

	case isTreasurySpend:
		// The referenced outpoint must be null.
		if !isNullOutpoint(&tx.TxIn[0].PreviousOutPoint) {
			str := "treasury spend transaction does not have a null outpoint"
			return ruleError(ErrBadTSpendOutpoint, str)
		}

		// The fraud proof must also be null.
		if !isNullFraudProof(tx.TxIn[0]) {
			str := "treasury spend transaction fraud proof is non-null"
			return ruleError(ErrBadTSpendFraudProof, str)
		}

		// Check script length of stake base signature.
		slen := len(tx.TxIn[0].SignatureScript)
		if slen != stake.TSpendScriptLen {
			str := fmt.Sprintf("treasury spend transaction script length of "+
				"%d is invalid (required: %d)", slen, stake.TSpendScriptLen)
			return ruleError(ErrBadTSpendScriptLen, str)
		}

	case isTreasuryAdd:
		if len(tx.TxOut) == 2 && tx.TxOut[1].Value == 0 {
			str := "treasury add transaction change cannot be 0"
			return ruleError(ErrInvalidTAddChange, str)
		}

		// Note the fallthrough.  Treasury add transactions require the default
		// test.  Do not move this case!
		fallthrough

	default:
		// Previous transaction outputs referenced by the inputs to this
		// transaction must not be null.
		for txInIdx, txIn := range tx.TxIn {
			prevOut := &txIn.PreviousOutPoint
			if isNullOutpoint(prevOut) {
				str := fmt.Sprintf("transaction input %d refers to previous "+
					"output that is null", txInIdx)
				return ruleError(ErrBadTxInput, str)
			}
		}
	}

	// Enforce additional rules on regular (non-stake) transactions.
	isStakeTx := isVote || isTicket || isRevocation || isTreasuryAdd ||
		isTreasurySpend || isTreasuryBase
	if !isStakeTx {
		// Note that prior to the explicit version upgrades agenda, transaction
		// script versions are allowed to go up to a max uint16, so fall back to
		// that value accordingly.
		maxAllowedScriptVer := ^uint16(0)
		switch {
		case explicitUpgradesActive:
			maxAllowedScriptVer = 0
		}

		for txOutIdx, txOut := range tx.TxOut {
			// Reject transaction script versions greater than the highest
			// currently supported version.  Any future consensus changes that
			// result in introduction of a new script version are expected to
			// update this code accordingly so that the newer transaction script
			// version can be used as a guaranteed proxy for an agenda having
			// passed and become active.
			//
			// It is also worth noting that this check only applies to regular
			// transactions because stake transactions are individually and
			// separately enforced to be a specific script version.
			if txOut.Version > maxAllowedScriptVer {
				str := fmt.Sprintf("script version %d is greater than the max "+
					"allowed version %d)", txOut.Version, maxAllowedScriptVer)
				return ruleError(ErrScriptVersionTooHigh, str)
			}

			// Ensure that non-stake transactions have no outputs with opcodes
			// that are not allowed outside of the stake transactions.
			hasOp, err := txscript.ContainsStakeOpCodes(txOut.PkScript,
				isTreasuryEnabled)
			if err != nil {
				return ruleError(ErrScriptMalformed, err.Error())
			}
			if hasOp {
				str := fmt.Sprintf("non-stake transaction output %d contains "+
					"stake opcode", txOutIdx)
				return ruleError(ErrRegTxCreateStakeOut, str)
			}
		}
	}

	return nil
}

// CheckTransaction performs several validation checks on a transaction that
// include both preliminary sanity checks that are context free as well as those
// which depend on whether or not an agenda is active.
//
// The flags may be used to specify which agendas should be considered as active
// in order to change how the validation rules are applied accordingly.
func CheckTransaction(tx *wire.MsgTx, params *chaincfg.Params, flags AgendaFlags) error {
	err := standalone.CheckTransactionSanity(tx, uint64(params.MaxTxSize))
	if err != nil {
		return standaloneToChainRuleError(err)
	}
	return checkTransactionContext(tx, params, flags)
}

// standaloneToChainRuleError attempts to convert the passed error from a
// [standalone.RuleError] to a [RuleError] with the equivalent error kind.  The
// error is simply passed through without modification if it is not a
// [standalone.RuleError], not one of the specifically recognized error kinds,
// or nil.
func standaloneToChainRuleError(err error) error {
	// Convert standalone package rule errors to blockchain rule errors.
	switch {
	case errors.Is(err, standalone.ErrUnexpectedDifficulty):
		return ruleError(ErrUnexpectedDifficulty, err.Error())
	case errors.Is(err, standalone.ErrHighHash):
		return ruleError(ErrHighHash, err.Error())
	case errors.Is(err, standalone.ErrNoTxInputs):
		return ruleError(ErrNoTxInputs, err.Error())
	case errors.Is(err, standalone.ErrNoTxOutputs):
		return ruleError(ErrNoTxOutputs, err.Error())
	case errors.Is(err, standalone.ErrTxTooBig):
		return ruleError(ErrTxTooBig, err.Error())
	case errors.Is(err, standalone.ErrBadTxOutValue):
		return ruleError(ErrBadTxOutValue, err.Error())
	case errors.Is(err, standalone.ErrFraudAmountIn):
		return ruleError(ErrFraudAmountIn, err.Error())
	case errors.Is(err, standalone.ErrDuplicateTxInputs):
		return ruleError(ErrDuplicateTxInputs, err.Error())
	case errors.Is(err, standalone.ErrInvalidTSpendExpiry):
		return ruleError(ErrInvalidTreasurySpendExpiry, err.Error())
	}

	return err
}

// checkProofOfWorkSanity ensures the block header bits which indicate the
// target difficulty is in min/max range and that the proof of work hash is less
// than the target difficulty as claimed.  This check is context free.
//
// NOTE: This version differs from checkProofOfWorkContext in that it is run in
// the context free sanity checks where the result of the vote to change the
// proof of work hash function is not available.  See the comments in the
// function itself for more details.
//
// The flags modify the behavior of this function as follows:
//   - BFNoPoWCheck: The check to ensure the block hash is less than the target
//     difficulty is not performed.
func checkProofOfWorkSanity(header *wire.BlockHeader, powLimit *big.Int, flags BehaviorFlags) error {
	// Only ensure the target difficulty bits are in the valid range when the
	// flag to avoid proof of work checks is set.
	if flags&BFNoPoWCheck == BFNoPoWCheck {
		err := standalone.CheckProofOfWorkRange(header.Bits, powLimit)
		return standaloneToChainRuleError(err)
	}

	// Perform all proof of work checks when the flag is not set:
	//
	// - The target difficulty must be larger than zero.
	// - The target difficulty must be less than the maximum allowed.
	// - The proof of work hash must be less than the claimed target.
	//
	// The ability to determine whether or not the blake3 proof of work agenda
	// is active is not possible here because that relies on additional context
	// that is not available in the context free checks.  However, it is
	// important to check proof of work here in the context free checks to
	// protect against various forms of malicious behavior.
	//
	// Thus, allow valid proof of work under both algorithms while rejecting
	// blocks that satisfy neither here in the context free checks and allow the
	// positional and contextual checks that happen later to ensure the proof of
	// work is valid specifically for the correct hash algorithm as determined
	// by the state of the blake3 proof of work agenda.
	powHashV1 := header.PowHashV1()
	err := standalone.CheckProofOfWork(&powHashV1, header.Bits, powLimit)
	if err != nil {
		powHashV2 := header.PowHashV2()
		err = standalone.CheckProofOfWork(&powHashV2, header.Bits, powLimit)
	}
	return standaloneToChainRuleError(err)
}

// checkBlockHeaderSanity performs some preliminary checks on a block header to
// ensure it is sane before continuing with processing.  These checks are
// context free.
//
// The flags do not modify the behavior of this function directly, however they
// are needed to pass along to checkProofOfWorkSanity.
func checkBlockHeaderSanity(header *wire.BlockHeader, timeSource MedianTimeSource, flags BehaviorFlags, chainParams *chaincfg.Params) error {
	// The stake validation height should always be at least stake enabled
	// height, so assert it because the code below relies on that assumption.
	stakeValidationHeight := uint32(chainParams.StakeValidationHeight)
	stakeEnabledHeight := uint32(chainParams.StakeEnabledHeight)
	if stakeEnabledHeight > stakeValidationHeight {
		return AssertError(fmt.Sprintf("checkBlockHeaderSanity called "+
			"with stake enabled height %d after stake validation "+
			"height %d", stakeEnabledHeight, stakeValidationHeight))
	}

	// Ensure the proof of work bits in the block header is in min/max range and
	// the proof of work hash is less than the target value described by the
	// bits.
	err := checkProofOfWorkSanity(header, chainParams.PowLimit, flags)
	if err != nil {
		return err
	}

	// A block timestamp must not have a greater precision than one second.
	// This check is necessary because Go time.Time values support
	// nanosecond precision whereas the consensus rules only apply to
	// seconds and it's much nicer to deal with standard Go time values
	// instead of converting to seconds everywhere.
	if !header.Timestamp.Equal(time.Unix(header.Timestamp.Unix(), 0)) {
		str := fmt.Sprintf("block timestamp of %v has a higher "+
			"precision than one second", header.Timestamp)
		return ruleError(ErrInvalidTime, str)
	}

	// Ensure the block time is not too far in the future.
	maxTimestamp := timeSource.AdjustedTime().Add(time.Second *
		MaxTimeOffsetSeconds)
	if header.Timestamp.After(maxTimestamp) {
		str := fmt.Sprintf("block timestamp of %v is too far in the "+
			"future", header.Timestamp)
		return ruleError(ErrTimeTooNew, str)
	}

	// A block must not contain any votes or revocations, its vote bits
	// must be 0x0001, and its final state must be all zeroes before
	// stake validation begins.
	if header.Height < stakeValidationHeight {
		if header.Voters > 0 {
			errStr := fmt.Sprintf("block at height %d commits to "+
				"%d votes before stake validation height %d",
				header.Height, header.Voters,
				stakeValidationHeight)
			return ruleError(ErrInvalidEarlyStakeTx, errStr)
		}

		if header.Revocations > 0 {
			errStr := fmt.Sprintf("block at height %d commits to "+
				"%d revocations before stake validation height %d",
				header.Height, header.Revocations,
				stakeValidationHeight)
			return ruleError(ErrInvalidEarlyStakeTx, errStr)
		}

		if header.VoteBits != earlyVoteBitsValue {
			errStr := fmt.Sprintf("block at height %d commits to "+
				"invalid vote bits before stake validation "+
				"height %d (expected %x, got %x)",
				header.Height, stakeValidationHeight,
				earlyVoteBitsValue, header.VoteBits)
			return ruleError(ErrInvalidEarlyVoteBits, errStr)
		}

		if header.FinalState != earlyFinalState {
			errStr := fmt.Sprintf("block at height %d commits to "+
				"invalid final state before stake validation "+
				"height %d (expected %x, got %x)",
				header.Height, stakeValidationHeight,
				earlyFinalState, header.FinalState)
			return ruleError(ErrInvalidEarlyFinalState, errStr)
		}
	}

	// A block must not contain fewer votes than the minimum required to
	// reach majority once stake validation height has been reached.
	if header.Height >= stakeValidationHeight {
		majority := (chainParams.TicketsPerBlock / 2) + 1
		if header.Voters < majority {
			errStr := fmt.Sprintf("block does not commit to enough "+
				"votes (min: %d, got %d)", majority,
				header.Voters)
			return ruleError(ErrNotEnoughVotes, errStr)
		}
	}

	// The block header must not claim to contain more votes than the
	// maximum allowed.
	if header.Voters > chainParams.TicketsPerBlock {
		errStr := fmt.Sprintf("block commits to too many votes (max: "+
			"%d, got %d)", chainParams.TicketsPerBlock, header.Voters)
		return ruleError(ErrTooManyVotes, errStr)
	}

	// The block must not contain more ticket purchases than the maximum
	// allowed.
	if header.FreshStake > chainParams.MaxFreshStakePerBlock {
		errStr := fmt.Sprintf("block commits to too many ticket "+
			"purchases (max: %d, got %d)",
			chainParams.MaxFreshStakePerBlock, header.FreshStake)
		return ruleError(ErrTooManySStxs, errStr)
	}

	return nil
}

// checkProofOfStake ensures that the provided ticket purchase pays at least the
// network minimum stake difficulty and the stake difficulty specified by the
// block header.
//
// NOTE: The provided transaction MUST be a valid ticket purchase or the
// function may panic.
func checkProofOfStake(ticket *wire.MsgTx, header *wire.BlockHeader, minStakeDiff int64) error {
	// The ticket price must not be below the stake difficulty claimed by
	// the block header.
	ticketPaidAmt := ticket.TxOut[submissionOutputIdx].Value
	if ticketPaidAmt < header.SBits {
		str := fmt.Sprintf("ticket %v pays less than the stake difficulty "+
			"committed to by the block header (%v < %v)", ticket.TxHash(),
			ticketPaidAmt, header.SBits)
		return ruleError(ErrNotEnoughStake, str)
	}

	// The ticket price must not be below the network minimum.
	if ticketPaidAmt < minStakeDiff {
		str := fmt.Sprintf("ticket %v pays less than the network minimum "+
			"stake difficulty of (%v < %v)", ticket.TxHash(), ticketPaidAmt,
			minStakeDiff)
		return ruleError(ErrStakeBelowMinimum, str)
	}

	return nil
}

// checkBlockDataSanity performs some preliminary checks on a block and its
// transactions to ensure it is sane before continuing with block processing.
// These checks are context free.
func checkBlockDataSanity(block *dcrutil.Block, chainParams *chaincfg.Params) error {
	// A block must have at least one regular transaction.
	msgBlock := block.MsgBlock()
	if len(msgBlock.Transactions) == 0 {
		return ruleError(ErrNoTransactions, "block does not contain any "+
			"transactions")
	}

	// A block must not exceed the maximum allowed block payload when serialized
	// and the block header must commit to the actual block size.
	//
	// This is a quick and context-free sanity check of the maximum block size
	// according to the wire protocol.  A separate consensus-specific block size
	// is enforced later that takes into account the network-specific block size
	// and the results of block size votes.  Typically that block size is more
	// restrictive than this one.
	serializedSize := msgBlock.SerializeSize()
	if err := checkBlockSizeSanity(int64(serializedSize)); err != nil {
		return err
	}
	header := &msgBlock.Header
	if header.Size != uint32(serializedSize) {
		str := fmt.Sprintf("serialized block is not size indicated in "+
			"header - got %d, expected %d", header.Size, serializedSize)
		return ruleError(ErrWrongBlockSize, str)
	}

	// txLoc houses the transaction tree and index within the tree at which a
	// transaction is encountered.
	type txLoc struct {
		tree  int8
		index uint32
	}

	// Do some preliminary checks on each regular transaction to ensure they
	// are sane.
	//
	// Also ensure there are no duplicate transactions.
	regularTxns := block.Transactions()
	stakeTxns := block.STransactions()
	numTotalTxns := len(regularTxns) + len(stakeTxns)
	blockTxns := make(map[chainhash.Hash]txLoc, numTotalTxns)
	maxTxSize := uint64(chainParams.MaxTxSize)
	for txIdx, tx := range regularTxns {
		err := standalone.CheckTransactionSanity(tx.MsgTx(), maxTxSize)
		if err != nil {
			return standaloneToChainRuleError(err)
		}

		hash := tx.Hash()
		if _, exists := blockTxns[*hash]; exists {
			str := fmt.Sprintf("regular tree contains duplicate transaction %v",
				hash)
			return ruleError(ErrDuplicateTx, str)
		}
		blockTxns[*hash] = txLoc{wire.TxTreeRegular, uint32(txIdx)}
	}

	// Do some preliminary checks on stake transactions that do not require
	// additional context to determine their type to ensure they are sane while
	// tallying the tickets.
	//
	// Also ensure all ticket purchases meet the minimum network difficulty and
	// the difficulty specified by the block header and that there are no
	// duplicate transactions.
	var totalTickets int64
	for txIdx, tx := range stakeTxns {
		stx := tx.MsgTx()
		err := standalone.CheckTransactionSanity(stx, maxTxSize)
		if err != nil {
			return standaloneToChainRuleError(err)
		}

		if stake.IsSStx(stx) {
			err := checkProofOfStake(stx, header, chainParams.MinimumStakeDiff)
			if err != nil {
				return err
			}

			totalTickets++
		}

		hash := tx.Hash()
		if _, exists := blockTxns[*hash]; exists {
			str := fmt.Sprintf("stake tree transaction %v duplicates a "+
				"transaction in the block", hash)
			return ruleError(ErrDuplicateTx, str)
		}
		blockTxns[*hash] = txLoc{wire.TxTreeStake, uint32(txIdx)}
	}

	// A block header must commit to the actual number of tickets purchased that
	// are in the block.
	if int64(header.FreshStake) != totalTickets {
		str := fmt.Sprintf("block header commitment to %d ticket purchases "+
			"does not match %d contained in the block", header.FreshStake,
			totalTickets)
		return ruleError(ErrFreshStakeMismatch, str)
	}

	// Restrict the allowed spend ordering of transactions in blocks.
	//
	// These conditions are otherwise implicitly rejected during contextual
	// transaction validation due to transaction processing order and output
	// maturity requirements.  Rejecting them here makes the requirements
	// explicit and avoids potentially significant additional work for
	// transactions that will ultimately be rejected.
	//
	// In particular:
	//
	// - Regular transactions must not spend outputs of transactions at or after
	//   their position in the regular tree of the same block (earlier
	//   transactions are allowed)
	//   - This intentionally includes outputs of the transaction itself even
	//     though constructing a self-referential transaction is computationally
	//     infeasible
	// - Regular transactions must not spend outputs of any stake transactions
	//   in the same block
	// - Stake transactions must not spend outputs of any transaction in the
	//   block, regardless of tree or position, with the exception of the
	//   explicitly permitted historical SBSS violations
	//
	// Note that these checks also prevent a theoretical case that is only
	// possible due to hash collisions that implicit checks alone would not.
	// Namely, those checks would technically allow a block to include a
	// transaction that spends the final unspent output of an existing
	// transaction from a previous block and then include a different
	// transaction with the same hash later in the same block.  These checks
	// intentionally reject that case as well even though finding distinct
	// transactions with the same hash is computationally infeasible.
	for txIdx, tx := range regularTxns {
		for txInIdx, txIn := range tx.MsgTx().TxIn {
			prevOut := &txIn.PreviousOutPoint
			loc, ok := blockTxns[prevOut.Hash]
			if !ok || loc.tree != prevOut.Tree {
				continue
			}

			switch {
			case loc.tree == wire.TxTreeRegular && loc.index >= uint32(txIdx):
				str := fmt.Sprintf("regular transaction input %s:%d spends "+
					"output %v created by the same or a later regular tree "+
					"transaction", tx.Hash(), txInIdx, txIn.PreviousOutPoint)
				return ruleError(ErrMissingTxOut, str)

			case loc.tree == wire.TxTreeStake:
				str := fmt.Sprintf("regular transaction input %s:%d spends "+
					"output %v created by a stake transaction in the same block",
					tx.Hash(), txInIdx, txIn.PreviousOutPoint)
				return ruleError(ErrMissingTxOut, str)
			}
		}
	}
	for _, tx := range stakeTxns {
		for txInIdx, txIn := range tx.MsgTx().TxIn {
			// Historical SBSS violations are explicitly permitted.
			prevOut := &txIn.PreviousOutPoint
			if prevOut.Tree == wire.TxTreeRegular && prevOut.Index == 0 &&
				isSBSSViolation(chainParams, block.Height(), &prevOut.Hash) {

				continue
			}

			// This intentionally does not check the tree because stake
			// transactions must not spend outputs of any transaction in the
			// block, regardless of tree or position.
			if _, ok := blockTxns[prevOut.Hash]; !ok {
				continue
			}
			str := fmt.Sprintf("stake transaction input %s:%d spends output %v "+
				"created by a transaction in the same block", tx.Hash(),
				txInIdx, txIn.PreviousOutPoint)
			return ruleError(ErrMissingTxOut, str)
		}
	}

	return nil
}

// checkBlockSanity performs some preliminary checks on a block (both its header
// and data) to ensure it is sane before continuing with block processing.
// These checks are context free.
//
// The flags do not modify the behavior of this function directly, however they
// are needed to pass along to [checkBlockHeaderSanity].
func checkBlockSanity(block *dcrutil.Block, timeSource MedianTimeSource, flags BehaviorFlags, chainParams *chaincfg.Params) error {
	header := &block.MsgBlock().Header
	err := checkBlockHeaderSanity(header, timeSource, flags, chainParams)
	if err != nil {
		return err
	}
	return checkBlockDataSanity(block, chainParams)
}

// CheckBlockSanity performs some preliminary checks on a block (both its header
// and data) to ensure it is sane before continuing with block processing.
// These checks are context free.
func CheckBlockSanity(block *dcrutil.Block, timeSource MedianTimeSource, chainParams *chaincfg.Params) error {
	return checkBlockSanity(block, timeSource, BFNone, chainParams)
}

// isDCP0005Violation returns whether or not the block is known to violate
// DCP0005.  Due to a bug that has since been fixed, some blocks were accepted
// that violated DCP0005 by still being submitted on an old block version
// (version 6 on mainnet) when the majority of the network had already upgraded
// to the new version specified by DCP0005 (version 7 on mainnet).
//
// The blocks that violated DCP0005 due to specifying the old version were
// otherwise valid and are whitelisted by this function so that they will be
// accepted when fully syncing the chain with assume valid disabled.
func isDCP0005Violation(network wire.CurrencyNet, header *wire.BlockHeader, blockHash *chainhash.Hash) bool {
	switch network {
	case wire.MainNet:
		// All blocks that violated DCP0005 on mainnet are version 6 and the
		// height of the last block that violated it is 430191.
		//
		// Avoid additional work for blocks that are either not that version or
		// are after the final height known to be a violation.
		if header.Version != 6 || header.Height > 430191 {
			return false
		}

		// Return whether or not the block is any of the following 5 mainnet
		// blocks that are known to violate DCP0005.
		return header.Height == 413762 && *blockHash == *block413762Hash ||
			header.Height == 414036 && *blockHash == *block414036Hash ||
			header.Height == 424011 && *blockHash == *block424011Hash ||
			header.Height == 428809 && *blockHash == *block428809Hash ||
			header.Height == 430191 && *blockHash == *block430191Hash

	case wire.TestNet3:
		// All blocks that violated DCP0005 on testnet are version 7 and the
		// height of the last block that violated it is 323282.
		//
		// Return true for all blocks of that version that are before the final
		// height known to be a violation so that the DCP0005 version check is
		// not enforced until after that point.
		return header.Version == 7 && header.Height <= 323282
	}

	return false
}

// isOldBlockVersionByMajority determines if the block version specified by the
// provided header should be rejected due to a majority of the network already
// being upgraded to a newer version.
//
// This function MUST be called with the chain state lock held (for reads).
func (b *BlockChain) isOldBlockVersionByMajority(header *wire.BlockHeader, blockHash *chainhash.Hash, prevNode *blockNode) bool {
	// Note that the latest block version for all networks other than the main
	// network is one higher.
	latestBlockVersion := int32(11)
	if b.chainParams.Net != wire.MainNet {
		latestBlockVersion++
	}

	// Blocks with a version greater than or equal to the latest enforced block
	// version are most certainly not an old version.
	if header.Version >= latestBlockVersion {
		return false
	}

	// Skip the version check for blocks that are known to violate DCP0005.  See
	// isDCP0005Violation for more details.
	if isDCP0005Violation(b.chainParams.Net, header, blockHash) {
		return false
	}

	// The block version is considered old once the majority of the network has
	// upgraded to a more recent version.
	rejectNumRequired := b.chainParams.BlockRejectNumRequired
	nextVersion := header.Version + 1
	return b.isMajorityVersion(nextVersion, prevNode, rejectNumRequired)
}

// checkDifficultyPositional ensures the difficulty specified in the block
// header matches the calculated difficulty based on the difficulty retarget
// rules and that the header satisfies that difficulty under the associated
// proof of work hash function.  These checks do not, and must not, rely on
// having the full block data of all ancestors available.
//
// The flags modify the behavior of this function as follows:
//   - BFNoPoWCheck: The check to ensure the block hash is less than the target
//     difficulty is not performed.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) checkDifficultyPositional(header *wire.BlockHeader, prevNode *blockNode, flags BehaviorFlags) error {
	// -------------------------------------------------------------------------
	// It is not always possible to determine whether the blake3 proof of work
	// agenda defined in DCP0011 is active using positional information alone
	// because doing so can require additional context that is not available
	// during positional validation.
	//
	// However, it is important to check for valid bits and proof of work in the
	// positional checks to protect against various forms of malicious behavior.
	//
	// Thus, when it is possible to definitively determine the state of the
	// agenda, only allow valid difficulty bits and proof of work per the
	// difficulty algorithm and proof of work function in effect.
	//
	// Otherwise, allow valid difficulty bits and proof of work under both
	// possibilities while rejecting blocks that satisfy neither and allow
	// the contextual checks that happen later to ensure the correct ones were
	// used.
	//
	// Note that the blake3 agenda simultaneously changes both the difficulty
	// algorithm and the proof of work hash function, so they must be enforced
	// as a pair.
	// -------------------------------------------------------------------------

	// checkSolved ensures the provided hash is less than the difficulty
	// specified in the block header unless the [BFNoPoWCheck] flag is set.
	checkSolved := func(powHash chainhash.Hash) error {
		if flags&BFNoPoWCheck == BFNoPoWCheck {
			return nil
		}
		err := standalone.CheckProofOfWorkHash(&powHash, header.Bits)
		return standaloneToChainRuleError(err)
	}

	// Ensure the difficulty specified in the block header matches the
	// calculated difficulty using the algorithm defined in DCP0011 and that the
	// header satisfies that difficulty under the associated blake3 proof of
	// work hash function when the blake3 proof of work agenda is known to be
	// active.
	const agendaID = chaincfg.VoteIDBlake3Pow
	agendaInfo, err := b.isAgendaActivePositionalByID(prevNode, agendaID)
	if err != nil {
		return err
	}
	if agendaInfo.isValid && agendaInfo.isActive {
		// It is fine to use this method because it makes use of the positional
		// agenda determination that was just established as active which means
		// it will not require the additional context that is not necessarily
		// available that it otherwise might.
		blake3Diff := b.calcNextBlake3Diff(prevNode)
		if header.Bits != blake3Diff {
			str := fmt.Sprintf("block difficulty of %d is not the expected "+
				"value of %d (difficulty algorithm: ASERT)", header.Bits,
				blake3Diff)
			return ruleError(ErrUnexpectedDifficulty, str)
		}
		return checkSolved(header.PowHashV2())
	}

	// Only the original difficulty algorithm needs to be checked when it is
	// impossible for the blake3 proof of work agenda to be active or the block
	// is not solved for blake3.
	//
	// Note that since the case where the blake3 proof of work agenda is known
	// to be active is already handled above, the only remaining way for the
	// agenda to be active is for it to have been voted in on networks that have
	// no historical agenda state specified which requires voting to be possible
	// (stake validation height), at least one interval of voting, and one
	// interval of being locked in.
	isSolvedBlake3 := func(header *wire.BlockHeader) bool {
		// This is intentionally not using the [checkSolved] helper because the
		// result is used as a heuristic to select the candidate-anchor path
		// rather than to enforce proof of work and therefore must not be
		// skipped when the [BFNoPoWCheck] flag is set.
		powHash := header.PowHashV2()
		err := standalone.CheckProofOfWorkHash(&powHash, header.Bits)
		return err == nil
	}
	rcai := int64(b.chainParams.RuleChangeActivationInterval)
	svh := b.chainParams.StakeValidationHeight
	firstPossibleActivationHeight := svh + rcai*2
	minBlake3BlockVersion := uint32(10)
	if !isMainNet(b.chainParams) {
		minBlake3BlockVersion++
	}
	isBlake3KnownInactive := agendaInfo.isValid && !agendaInfo.isActive
	isBlake3PossiblyActive := !isBlake3KnownInactive &&
		uint32(header.Version) >= minBlake3BlockVersion &&
		int64(header.Height) >= firstPossibleActivationHeight
	if !isBlake3PossiblyActive || !isSolvedBlake3(header) {
		// Ensure the difficulty specified in the block header matches the
		// calculated difficulty based on the difficulty retarget rules for the
		// blake256 hash algorithm used at Decred launch and that the header
		// satisfies that difficulty under the associated blake256 proof of work
		// hash function.
		blake256Diff := b.calcNextBlake256Diff(prevNode, header.Timestamp)
		if header.Bits != blake256Diff {
			str := fmt.Sprintf("block difficulty of %d is not the expected "+
				"value of %d (difficulty algorithm: EMA)", header.Bits,
				blake256Diff)
			return ruleError(ErrUnexpectedDifficulty, str)
		}
		return checkSolved(header.PowHashV1())
	}

	// At this point, the blake3 proof of work agenda is possibly active and the
	// block is solved using blake3, so the agenda is very likely active.
	//
	// Calculating the required difficulty once the agenda activates for the
	// algorithm defined in DCP0011 requires the block prior to the activation
	// of the agenda as an anchor.  However, as previously discussed, the
	// additional context needed to definitively determine when the agenda
	// activated is not always available here in the positional checks.
	//
	// In light of that, the following logic uses the fact that the agenda could
	// have only possibly activated at a rule change activation interval to
	// iterate backwards one interval at a time through all possible candidate
	// anchors until one of them results in a required difficulty that matches.
	//
	// In the case there is a match, the header is assumed to be valid enough to
	// make it through the positional checks.
	//
	// As an additional optimization to avoid a bunch of extra work during the
	// initial header sync, a candidate anchor that results in a matching
	// required difficulty is cached and tried first on subsequent descendant
	// headers since it is very likely to be the correct one.
	cachedCandidate := b.cachedBlake3WorkDiffCandidateAnchor.Load()
	if cachedCandidate != nil && cachedCandidate.IsAncestorOf(prevNode) {
		blake3Diff := b.calcNextBlake3DiffFromAnchor(prevNode, cachedCandidate)
		if header.Bits == blake3Diff {
			return nil
		}
	}

	// Iterate backwards through all possible anchor candidates which
	// consist of the final blocks of previous rule change activation
	// intervals so long as the block also has a version that is at least
	// the minimum version that is enforced before voting on the agenda
	// could have even started and the agenda could still possibly be
	// active.
	finalNodeHeight := calcWantHeight(svh, rcai, int64(header.Height))
	candidate := prevNode.Ancestor(finalNodeHeight)
	for candidate != nil &&
		uint32(candidate.blockVersion) >= minBlake3BlockVersion &&
		candidate.height >= firstPossibleActivationHeight-1 {

		blake3Diff := b.calcNextBlake3DiffFromAnchor(prevNode, candidate)
		if header.Bits == blake3Diff {
			b.cachedBlake3WorkDiffCandidateAnchor.Store(candidate)
			return nil
		}
		candidate = candidate.RelativeAncestor(rcai)
	}

	// At this point, none of the possible difficulties for blake3 matched, so
	// the agenda is very likely not actually active and therefore the only
	// remaining valid option is the original difficulty algorithm.
	//
	// Ensure the difficulty specified in the block header matches the
	// calculated difficulty based on the previous block and difficulty retarget
	// rules for the blake256 hash algorithm used at Decred launch and that the
	// header satisfies that difficulty under the associated blake256 proof of
	// work hash function.
	blake256Diff := b.calcNextBlake256Diff(prevNode, header.Timestamp)
	if header.Bits != blake256Diff {
		str := fmt.Sprintf("block difficulty of %d is not the expected value "+
			"of %d (difficulty algorithm: EMA)", header.Bits, blake256Diff)
		return ruleError(ErrUnexpectedDifficulty, str)
	}
	return checkSolved(header.PowHashV1())
}

// checkBlockHeaderPositional performs several validation checks on the block
// header which depend on its position within the block chain and having the
// headers of all ancestors available.  These checks do not, and must not, rely
// on having the full block data of all ancestors available.
//
// The flags modify the behavior of this function as follows:
//   - BFFastAdd: All checks except those involving comparing the header against
//     the checkpoints and expected height are not performed.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) checkBlockHeaderPositional(header *wire.BlockHeader, prevNode *blockNode, flags BehaviorFlags) error {
	// The genesis block is valid by definition.
	if prevNode == nil {
		return nil
	}

	fastAdd := flags&BFFastAdd == BFFastAdd
	if !fastAdd {
		// Ensure the timestamp for the block header is after the
		// median time of the last several blocks (medianTimeBlocks).
		medianTime := prevNode.CalcPastMedianTime()
		if !header.Timestamp.After(medianTime) {
			str := "block timestamp of %v is not after expected %v"
			str = fmt.Sprintf(str, header.Timestamp, medianTime)
			return ruleError(ErrTimeTooOld, str)
		}

		// A block on the test network must have a timestamp that is at least
		// one minute after the previous one once the maximum allowed difficulty
		// has been reached.  This helps throttle ASICs and GPUs since it's not
		// reasonable to require high-powered hardware to keep the test network
		// running smoothly.
		//
		// This rule is only active on the version 3 test network once the max
		// diff activation height has been reached.
		blockHeight := prevNode.height + 1
		if b.minTestNetTarget != nil &&
			header.Bits <= b.minTestNetDiffBits && (!b.isTestNet3() ||
			blockHeight >= testNet3MaxDiffActivationHeight) {

			minTime := time.Unix(prevNode.timestamp, 0).Add(time.Minute)
			if header.Timestamp.Before(minTime) {
				str := "testnet block timestamp of %v is before required %v"
				str = fmt.Sprintf(str, header.Timestamp, minTime)
				return ruleError(ErrTimeTooOld, str)
			}
		}

		// Ensure the difficulty specified in the block header matches the
		// calculated difficulty based on the difficulty retarget rules.
		err := b.checkDifficultyPositional(header, prevNode, flags)
		if err != nil {
			return err
		}
	}

	// The height of this block is one more than the referenced previous
	// block.
	blockHeight := prevNode.height + 1

	// Ensure the header commits to the correct height based on the height it
	// actually connects in the blockchain.
	if int64(header.Height) != blockHeight {
		errStr := fmt.Sprintf("block header commitment to height %d "+
			"does not match chain height %d", header.Height,
			blockHeight)
		return ruleError(ErrBadBlockHeight, errStr)
	}

	// Prevent blocks that fork the main chain prior to the old fork rejection
	// checkpoint.  This prevents storage of new, otherwise valid, block headers
	// which build off of old blocks that are likely at a much easier difficulty
	// and therefore could be used to waste cache and disk space.
	checkpoint := b.rejectForksCheckpoint
	blockHash := header.BlockHash()
	if checkpoint != nil && blockHeight < checkpoint.height &&
		(!prevNode.IsAncestorOf(checkpoint) ||
			b.index.LookupNode(&blockHash) == nil) {

		str := fmt.Sprintf("block at height %d forks the main chain before "+
			"the fork rejection checkpoint at height %d", blockHeight,
			checkpoint.height)
		return ruleError(ErrForkTooOld, str)
	}

	// Reject version 3 test network chains that are not specifically the chain
	// used to activate maximum difficulty semantics.
	if b.isTestNet3() && blockHeight == testNet3MaxDiffActivationHeight &&
		blockHash != *block962928Hash {

		str := fmt.Sprintf("block at height %d does not match checkpoint hash",
			blockHeight)
		return ruleError(ErrBadMaxDiffCheckpoint, str)
	}

	if !fastAdd {
		// Reject old version blocks once a majority of the network has
		// upgraded.
		if b.isOldBlockVersionByMajority(header, &blockHash, prevNode) {
			str := "new blocks with version %d are no longer valid"
			str = fmt.Sprintf(str, header.Version)
			return ruleError(ErrBlockVersionTooOld, str)
		}
	}

	return nil
}

// checkBlockDataPositional performs several validation checks on the block data
// (not including the header) which depend on its position within the block
// chain and having the headers of all ancestors available.  These checks do
// not, and must not, rely on having the full block data of all ancestors
// available.
//
// The flags modify the behavior of this function as follows:
//   - BFFastAdd: The transactions are not checked to see if they are expired.
//
// This function is safe for concurrent access.
func (b *BlockChain) checkBlockDataPositional(block *dcrutil.Block, prevNode *blockNode, flags BehaviorFlags) error {
	// The genesis block is valid by definition.
	if prevNode == nil {
		return nil
	}

	fastAdd := flags&BFFastAdd == BFFastAdd
	if !fastAdd {
		// The height of this block is one more than the referenced previous
		// block.
		blockHeight := prevNode.height + 1

		// Ensure all transactions in the block are not expired.
		for _, tx := range block.Transactions() {
			if IsExpired(tx, blockHeight) {
				str := fmt.Sprintf("block contains expired regular "+
					"transaction %v (expiration height %d)", tx.Hash(),
					tx.MsgTx().Expiry)
				return ruleError(ErrExpiredTx, str)
			}
		}
		for _, stx := range block.STransactions() {
			if IsExpired(stx, blockHeight) {
				str := fmt.Sprintf("block contains expired stake "+
					"transaction %v (expiration height %d)", stx.Hash(),
					stx.MsgTx().Expiry)
				return ruleError(ErrExpiredTx, str)
			}
		}
	}

	return nil
}

// checkBlockPositional performs several validation checks on the block (both
// its header and data) which depend on its position within the block chain and
// having the headers of all ancestors available.  These checks do not, and must
// not, rely on having the full block data of all ancestors available.
//
// The flags do not modify the behavior of this function directly, however they
// are needed to pass along to [BlockChain.checkBlockHeaderPositional] and
// [BlockChain.checkBlockDataPositional].
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) checkBlockPositional(block *dcrutil.Block, prevNode *blockNode, flags BehaviorFlags) error {
	// The genesis block is valid by definition.
	if prevNode == nil {
		return nil
	}

	// Perform all block header related validation checks that depend on its
	// position within the block chain and having the headers of all
	// ancestors available, but do not rely on having the full block data of
	// all ancestors available.
	header := &block.MsgBlock().Header
	err := b.checkBlockHeaderPositional(header, prevNode, flags)
	if err != nil {
		return err
	}

	// Perform all block data related validation checks that depend on its
	// position within the block chain and having the headers of all ancestors
	// available, but do not rely on having the full block data of all ancestors
	// available.
	return b.checkBlockDataPositional(block, prevNode, flags)
}

// checkProofOfWorkContext ensures the proof of work hash is less than the
// target difficulty indicated by the block header difficulty bits.
//
// NOTE: This does not ensure the target difficulty is in the valid min/max
// range since that is already handled in checkProofOfWorkSanity which is
// required to have been called prior.
//
// The flags modify the behavior of this function as follows:
//   - BFNoPoWCheck: The check to ensure the block hash is less than the target
//     difficulty is not performed.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) checkProofOfWorkContext(header *wire.BlockHeader, prevNode *blockNode, flags BehaviorFlags) error {
	// Nothing to do when the flag to avoid proof of work checks is set.
	if flags&BFNoPoWCheck == BFNoPoWCheck {
		return nil
	}

	// Choose the proof of work mining algorithm based on the result of the vote
	// for the blake3 proof of work agenda.
	isBlake3PowActive, err := b.isBlake3PowAgendaActive(prevNode)
	if err != nil {
		return err
	}
	powHashFn := header.PowHashV1
	if isBlake3PowActive {
		powHashFn = header.PowHashV2
	}

	// Ensure the proof of work hash is less than the claimed target.
	powHash := powHashFn()
	err = standalone.CheckProofOfWorkHash(&powHash, header.Bits)
	return standaloneToChainRuleError(err)
}

// checkBlockHeaderContext performs several validation checks on the block
// header which depend on having the full block data for all of its ancestors
// available.  This includes checks which depend on tallying the results of
// votes, because votes are part of the block data.
//
// It should be noted that rule changes that have become buried deep enough
// typically will eventually be transitioned to using well-known activation
// points for efficiency purposes at which point the associated checks no longer
// require having direct access to the historical votes, and therefore may be
// transitioned to checkBlockHeaderPositional at that time.  Conversely, any
// checks in that function which become conditional based on the results of a
// vote will necessarily need to be transitioned to this function.
//
// The flags modify the behavior of this function as follows:
//
// BFFastAdd:
//   - The difficulty bits value is not checked to ensure it matches the next
//     required calculated value
//   - The stake difficulty is not checked to ensure it matches the next
//     required calculated value
//   - The stake version is not check to ensure it matches the expected version
//   - The pool size commitment is not checked
//   - The ticket lottery final state is not checked
//
// BFNoPoWCheck:
//   - The check to ensure the block hash is less than the target difficulty is
//     not performed
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) checkBlockHeaderContext(header *wire.BlockHeader, prevNode *blockNode, flags BehaviorFlags) error {
	// The genesis block is valid by definition.
	if prevNode == nil {
		return nil
	}

	// Ensure the proof of work bits in the block header is in min/max range and
	// the proof of work hash is less than the target value described by the
	// bits.
	//
	// Note that the bits have already been validated to ensure they are in the
	// min/max range in the header sanity checks.
	err := b.checkProofOfWorkContext(header, prevNode, flags)
	if err != nil {
		return err
	}

	fastAdd := flags&BFFastAdd == BFFastAdd
	if !fastAdd {
		// Ensure the difficulty specified in the block header matches the
		// calculated difficulty based on the previous block and difficulty
		// retarget rules.
		expDiff, err := b.calcNextRequiredDifficulty(prevNode, header.Timestamp)
		if err != nil {
			return err
		}
		if header.Bits != expDiff {
			str := fmt.Sprintf("block difficulty of %d is not the expected "+
				"value of %d", header.Bits, expDiff)
			return ruleError(ErrUnexpectedDifficulty, str)
		}

		// Ensure the stake difficulty specified in the block header
		// matches the calculated difficulty based on the previous block
		// and difficulty retarget rules.
		expSDiff, err := b.calcNextRequiredStakeDifficulty(prevNode)
		if err != nil {
			return err
		}
		if header.SBits != expSDiff {
			str := fmt.Sprintf("block stake difficulty of %d is not the "+
				"expected value of %d", header.SBits, expSDiff)
			return ruleError(ErrUnexpectedDifficulty, str)
		}

		// Enforce the stake version in the header once a majority of
		// the network has upgraded to version 3 blocks.
		if header.Version >= 3 && b.isMajorityVersion(3, prevNode,
			b.chainParams.BlockEnforceNumRequired) {

			expectedStakeVer := b.calcStakeVersion(prevNode)
			if header.StakeVersion != expectedStakeVer {
				str := fmt.Sprintf("block stake version of %d "+
					"is not the expected version of %d",
					header.StakeVersion, expectedStakeVer)
				return ruleError(ErrBadStakeVersion, str)
			}
		}

		// Ensure the header commits to the correct pool size based on
		// its position within the chain.
		parentStakeNode, err := b.fetchStakeNode(prevNode)
		if err != nil {
			return err
		}
		calcPoolSize := uint32(parentStakeNode.PoolSize())
		if header.PoolSize != calcPoolSize {
			errStr := fmt.Sprintf("block header commitment to "+
				"pool size %d does not match expected size %d",
				header.PoolSize, calcPoolSize)
			return ruleError(ErrPoolSize, errStr)
		}

		// Ensure the header commits to the correct final state of the
		// ticket lottery.
		calcFinalState := parentStakeNode.FinalState()
		if header.FinalState != calcFinalState {
			errStr := fmt.Sprintf("block header commitment to "+
				"final state of the ticket lottery %x does not "+
				"match expected value %x", header.FinalState,
				calcFinalState)
			return ruleError(ErrInvalidFinalState, errStr)
		}
	}

	return nil
}

// checkCoinbaseUniqueHeight checks to ensure that for all blocks height > 1 the
// coinbase contains the height encoding to make coinbase hash collisions
// impossible.
func checkCoinbaseUniqueHeight(blockHeight int64, block *dcrutil.Block, treasuryEnabled bool) error {
	// Block 0 and 1 are special and don't need the coinbase height checks.
	if blockHeight < 2 {
		return nil
	}

	// Choose the correct output that encodes the height depending on whether
	// or not the treasury agenda is active.
	//
	// Prior to activation of the agenda, output 0 is the project subsidy and
	// output 1 encodes the height.  Once the agenda is active, the project
	// subsidy is moved to the treasurybase in the stake tree and thus output 0
	// then encodes the height.
	nullDataOutIdx := 1
	if treasuryEnabled {
		nullDataOutIdx = 0
	}

	// There must be at least enough outputs to contain the one that encodes the
	// height.
	coinbaseTx := block.MsgBlock().Transactions[0]
	if len(coinbaseTx.TxOut) < nullDataOutIdx+1 {
		str := fmt.Sprintf("block %s is missing required coinbase outputs ("+
			"num outputs: %d, min required: %d)", block.Hash(),
			len(coinbaseTx.TxOut), nullDataOutIdx+1)
		return ruleError(ErrFirstTxNotCoinbase, str)
	}

	// Only version 0 scripts are currently valid.
	const scriptVersion = 0
	nullDataOut := coinbaseTx.TxOut[nullDataOutIdx]
	if nullDataOut.Version != scriptVersion {
		str := fmt.Sprintf("block %s coinbase output %d script version %d is "+
			"not the required version %d", block.Hash(), nullDataOutIdx,
			nullDataOut.Version, scriptVersion)
		return ruleError(ErrFirstTxNotCoinbase, str)
	}

	// The nulldata in the coinbase must be a single OP_RETURN followed by a
	// data push up to maxUniqueCoinbaseNullDataSize bytes and the first 4 bytes
	// of that data must be the encoded height of the block so that every
	// coinbase created has a unique transaction hash.
	//
	// NOTE: This is intentionally not using script type determination functions
	// from stdscript because those are specifically for standardness checks
	// which can change over time and this function enforces consensus rules.
	//
	// Also of note is that technically normal nulldata scripts support encoding
	// numbers via small opcodes, however, for legacy reasons, the consensus
	// rules require the block height to be encoded as a 4-byte little-endian
	// uint32 pushed via a normal data push, as opposed to using the normal
	// number handling semantics of scripts, so this is specialized to
	// accommodate that.
	var nullData []byte
	pkScript := nullDataOut.PkScript
	if len(pkScript) > 1 && pkScript[0] == txscript.OP_RETURN {
		tokenizer := txscript.MakeScriptTokenizer(scriptVersion, pkScript[1:])
		if tokenizer.Next() && tokenizer.Done() && tokenizer.Opcode() <=
			txscript.OP_PUSHDATA4 {

			nullData = tokenizer.Data()
		}
	}
	if len(nullData) > maxUniqueCoinbaseNullDataSize {
		str := fmt.Sprintf("block %s coinbase output %d pushes %d bytes which "+
			"is more than allowed value of %d", block.Hash(), nullDataOutIdx,
			len(nullData), maxUniqueCoinbaseNullDataSize)
		return ruleError(ErrFirstTxNotCoinbase, str)
	}
	if len(nullData) < 4 {
		str := fmt.Sprintf("block %s coinbase output %d pushes %d bytes which "+
			"is too short to encode height", block.Hash(), nullDataOutIdx,
			len(nullData))
		return ruleError(ErrFirstTxNotCoinbase, str)
	}

	// Check the height and ensure it is correct.
	cbHeight := binary.LittleEndian.Uint32(nullData[0:4])
	if cbHeight != uint32(blockHeight) {
		header := &block.MsgBlock().Header
		str := fmt.Sprintf("block %s coinbase output %d encodes height %d "+
			"instead of expected height %d (prev block: %s, header height %d)",
			block.Hash(), nullDataOutIdx, cbHeight, uint32(blockHeight),
			header.PrevBlock, header.Height)
		return ruleError(ErrCoinbaseHeight, str)
	}

	return nil
}

// checkTreasurybaseUniqueHeight ensures that for all blocks height > 1 the
// treasurybase contains the height encoding to make treasurybase hash
// collisions impossible.
func checkTreasurybaseUniqueHeight(blockHeight int64, block *dcrutil.Block) error {
	// Block 0 and 1 are special and don't need the treasurybase height checks.
	if blockHeight < 2 {
		return nil
	}

	if len(block.MsgBlock().STransactions) == 0 {
		return AssertError(fmt.Sprintf("checkTreasurybaseUniqueHeight must be "+
			"called with a block that has already been verified to have at "+
			"least one stake transaction (block %s)", block.Hash()))
	}

	// Treasurybase output 0 is the subsidy and output 1 encodes the height.
	const nullDataOutIdx = 1
	trsybaseTx := block.MsgBlock().STransactions[0]
	if len(trsybaseTx.TxOut) < nullDataOutIdx+1 {
		str := fmt.Sprintf("block %s is missing required OP_RETURN output ("+
			"num outputs: %d, min required: %d) ", block.Hash(),
			len(trsybaseTx.TxOut), nullDataOutIdx+1)
		return ruleError(ErrFirstTxNotTreasurybase, str)
	}

	// Only version 0 scripts are currently valid.
	const scriptVersion = 0
	nullDataOut := trsybaseTx.TxOut[nullDataOutIdx]
	if nullDataOut.Version != scriptVersion {
		str := fmt.Sprintf("block %s treasurybase output %d script version %d "+
			"is not the required version %d", block.Hash(), nullDataOutIdx,
			nullDataOut.Version, scriptVersion)
		return ruleError(ErrFirstTxNotTreasurybase, str)
	}

	// The nulldata in the treasurybase must be a single OP_RETURN followed by a
	// data push of 12 bytes which encodes the height of the block followed by
	// random data.
	//
	// NOTE: This is intentionally not using script type determination functions
	// from stdscript because those are specifically for standardness checks
	// which can change over time and this function enforces consensus rules.
	//
	// Also of note is that technically normal nulldata scripts support encoding
	// numbers via small opcodes, however, for legacy reasons, the consensus
	// rules require the block height to be encoded as a 4-byte little-endian
	// uint32 pushed via a normal data push, as opposed to using the normal
	// number handling semantics of scripts, so this is specialized to
	// accommodate that.
	var nullData []byte
	pkScript := nullDataOut.PkScript
	if len(pkScript) == 14 && pkScript[0] == txscript.OP_RETURN &&
		pkScript[1] == txscript.OP_DATA_12 {

		nullData = pkScript[2:6] // Encoded height.
	}
	if len(nullData) != 4 {
		str := fmt.Sprintf("block %s treasurybase output %d is invalid",
			block.Hash(), nullDataOutIdx)
		return ruleError(ErrTreasurybaseTxNotOpReturn, str)
	}

	// Check the height and ensure it is correct.
	encodedHeight := binary.LittleEndian.Uint32(nullData[0:4])
	if encodedHeight != uint32(blockHeight) {
		header := &block.MsgBlock().Header
		str := fmt.Sprintf("block %s treasurybase output %d encodes height %d "+
			"instead of expected height %d (prev block: %s, header height %d)",
			block.Hash(), nullDataOutIdx, encodedHeight, uint32(blockHeight),
			header.PrevBlock, header.Height)
		return ruleError(ErrTreasurybaseHeight, str)
	}

	return nil
}

// checkTicketRedeemers performs validation of all votes and revocations in the
// block.  The validation rules include:
//   - Votes MUST spend tickets that are actually allowed to vote per the
//     lottery
//   - Revocations MUST spend tickets that were missed or have expired
//   - If the automatic ticket revocations agenda is active, then the block MUST
//     contain revocation transactions for all tickets that will become missed
//     or expired as of that block
//
// This function is safe for concurrent access.
func checkTicketRedeemers(voteTicketHashes, revocationTicketHashes, winners,
	expiringNextBlock []chainhash.Hash,
	existsMissedTicket func(ticket chainhash.Hash) bool,
	isAutoRevocationsEnabled bool) error {

	// Determine the winning ticket hashes and create a map that tracks whether
	// a vote exists in the block for each winning hash.
	winningHashes := make(map[chainhash.Hash]bool, len(winners))
	for _, ticketHash := range winners {
		winningHashes[ticketHash] = false
	}

	// Iterate through all votes in the block, validate that they are spending
	// tickets that are eligible to vote, and mark the corresponding winning
	// hash as voted in the winning hashes map.
	for _, voteTicketHash := range voteTicketHashes {
		// Ensure the ticket being spent is actually eligible to vote in this
		// block.
		if _, ok := winningHashes[voteTicketHash]; !ok {
			errStr := fmt.Sprintf("block contains vote for "+
				"ineligible ticket %s (eligible tickets: %s)",
				voteTicketHash, winners)
			return ruleError(ErrTicketUnavailable, errStr)
		}

		// Mark that a vote exists for the ticket hash.
		winningHashes[voteTicketHash] = true
	}

	// Create a map of the ticket hashes that will become missed as of the
	// block.
	missedTicketHashes := make(map[chainhash.Hash]struct{}, len(winningHashes))
	for ticketHash, hasVote := range winningHashes {
		// If a winning ticket does not have a vote in this block, it will be
		// missed.
		if !hasVote {
			missedTicketHashes[ticketHash] = struct{}{}
		}
	}
	numMissed := len(missedTicketHashes)

	// Create a map of the ticket hashes that will become expired as of the
	// block.
	numExpiring := len(expiringNextBlock)
	expiringTicketHashes := make(map[chainhash.Hash]struct{}, numExpiring)
	for _, ticketHash := range expiringNextBlock {
		expiringTicketHashes[ticketHash] = struct{}{}
	}

	// Create a map of the ticket hashes that are being revoked in the block.
	revokedTicketHashes := make(map[chainhash.Hash]struct{},
		numMissed+numExpiring)

	// Iterate through all revocations in the block, validate that they are
	// spending tickets that are eligible to be revoked, and add the revocation
	// to the revocations map.
	for _, revocationTicketHash := range revocationTicketHashes {
		// Determine if the ticket being revoked will become missed or expired
		// as of this block.
		_, missedInBlock := missedTicketHashes[revocationTicketHash]
		_, expiringInBlock := expiringTicketHashes[revocationTicketHash]
		missedOrExpiredInBlock := missedInBlock || expiringInBlock

		// Ensure the ticket being spent is actually eligible to be revoked in
		// this block.  If the automatic ticket revocations agenda is active,
		// then revocations are allowed if the ticket will become missed or
		// expired as of this block.
		eligible := (isAutoRevocationsEnabled && missedOrExpiredInBlock) ||
			existsMissedTicket(revocationTicketHash)
		if !eligible {
			errStr := fmt.Sprintf("block contains revocation of ineligible ticket %s",
				revocationTicketHash)
			return ruleError(ErrInvalidSSRtx, errStr)
		}

		// Add the ticket hash to the revoked hashes map.
		revokedTicketHashes[revocationTicketHash] = struct{}{}
	}

	// If the automatic ticket revocations agenda is active, then the block MUST
	// contain revocation transactions for all tickets that will become missed
	// or expired as of this block.
	if isAutoRevocationsEnabled {
		// Check that the block contains revocations for the tickets that will
		// become missed as of this block.
		for ticketHash := range missedTicketHashes {
			if _, ok := revokedTicketHashes[ticketHash]; !ok {
				errStr := fmt.Sprintf("block does not contain a revocation for ticket "+
					"that is becoming missed as of this block: %s", ticketHash)
				return ruleError(ErrNoMissedTicketRevocation, errStr)
			}
		}

		// Check that the block contains revocations for the tickets that will
		// become expired as of this block.
		for ticketHash := range expiringTicketHashes {
			if _, ok := revokedTicketHashes[ticketHash]; !ok {
				errStr := fmt.Sprintf("block does not contain a revocation for ticket "+
					"that is becoming expired as of this block: %s", ticketHash)
				return ruleError(ErrNoExpiredTicketRevocation, errStr)
			}
		}
	}

	return nil
}

// checkBlockSizeSanity validates the provided serialized block does not exceed
// the maximum block size according to the wire protocol.  Even though the wire
// protocol already prevents blocks bigger than this limit, there are other
// methods of receiving a block that might not have been checked already.
//
// This is NOT the same as the maximum block size allowed by consensus.
//
// The consensus block size limit is an independent value that is enforced
// separately and takes into account the network-specific block size and the
// results of block size votes.  Typically that block size is more restrictive
// than this one.
//
// The purpose of this limit is to prevent DoS vectors before the context needed
// to definitively determine the independent consensus block size limit is
// available.
//
// This check is context free.
func checkBlockSizeSanity(serializedSize int64) error {
	if serializedSize > wire.MaxBlockPayload {
		str := fmt.Sprintf("serialized block is too big - got %d, "+
			"max %d", serializedSize, wire.MaxBlockPayload)
		return ruleError(ErrBlockTooBig, str)
	}

	return nil
}

// merkleRootVariant defines the available variants for merkle root
// calculations.
type merkleRootVariant uint8

const (
	// mrvOriginal specifies the original merkle root semantics that were in
	// effect at initial launch.  In particular, the normal merkle root field of
	// the header commits to the regular transaction tree and the stake root
	// (also referred to as the commitment root) field of the header commits to
	// the stake transaction tree.
	mrvOriginal merkleRootVariant = iota

	// mrvDCP0005 specifies the updated merkle root semantics specified by
	// DCP0005.  In particular, the merkle root field of the header commits to
	// both the regular and stake transaction trees.
	mrvDCP0005
)

// checkMerkleRoots validates the merkle root(s) in the block header match the
// calculated value(s) according to the provided merkle root variant.  It panics
// if an invalid variant is passed.
//
// For [mrvOriginal], the regular transaction tree must match the merkle root
// field and the stake transaction tree must match the stake root field.
//
// For [mrvDCP0005], the merkle root field of the header is required to be the
// root of a merkle tree that has the individual merkle roots of the two
// transaction trees as leaves.
//
// This function is safe for concurrent access.
func checkMerkleRoots(block *wire.MsgBlock, variant merkleRootVariant) error {
	header := &block.Header

	switch variant {
	case mrvOriginal:
		// Build merkle tree and ensure the calculated merkle root matches the
		// entry in the block header.
		wantMerkleRoot := standalone.CalcTxTreeMerkleRoot(block.Transactions)
		if header.MerkleRoot != wantMerkleRoot {
			str := fmt.Sprintf("block merkle root is invalid - block header "+
				"indicates %v, but calculated value is %v", header.MerkleRoot,
				wantMerkleRoot)
			return ruleError(ErrBadMerkleRoot, str)
		}

		// Build the stake tx tree merkle root too and check it.
		wantStakeRoot := standalone.CalcTxTreeMerkleRoot(block.STransactions)
		if header.StakeRoot != wantStakeRoot {
			str := fmt.Sprintf("block stake merkle root is invalid - block "+
				"header indicates %v, but calculated value is %v",
				header.StakeRoot, wantStakeRoot)
			return ruleError(ErrBadMerkleRoot, str)
		}

		return nil

	case mrvDCP0005:
		// Build the two merkle trees and use their calculated merkle roots as
		// leaves to another merkle tree and ensure the final calculated merkle
		// root matches the entry in the block header.
		wantMerkleRoot := standalone.CalcCombinedTxTreeMerkleRoot(
			block.Transactions, block.STransactions)
		if header.MerkleRoot != wantMerkleRoot {
			str := fmt.Sprintf("block merkle root is invalid - block header "+
				"indicates %v, but calculated value is %v", header.MerkleRoot,
				wantMerkleRoot)
			return ruleError(ErrBadMerkleRoot, str)
		}

		return nil
	}

	panic(fmt.Sprintf("unknown merkle root algorithm specified - %d", variant))
}

// checkBlockDataPreconditions performs checks that must be completed before any
// further validation of the block data.  In particular, it ensures the
// serialized block is within the applicable size limit and that its header
// commits to the transaction data.  The returned boolean indicates whether or
// not the data commitment is definitively known to be valid.
//
// These checks present a challenge by causing a circular dependency.  They must
// be performed before further validation of the block data because failures in
// uncommitted data cannot safely be attributed to the block header.  However,
// before [blockIndex.CanValidate] is true, the active agendas required to apply
// these checks cannot necessarily be determined because they depend on votes
// contained in ancestor block data.
//
// Since the activation results of all currently relevant agendas are fixed
// historical facts, the circular dependency is currently resolved by relying on
// the well-known activation blocks for each supported network.
//
// Any future consensus changes that affect checks performed by this function
// require great care to avoid introducing incorrect or exploitable behavior.
// In particular, when a check depends on an agenda whose state cannot yet be
// determined, this early validation path must conservatively account for every
// consensus rule that could apply.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) checkBlockDataPreconditions(block *dcrutil.Block, prevNode *blockNode) (bool, error) {
	// A block must not exceed the maximum allowed block payload when
	// serialized.
	//
	// This is a quick and context-free sanity check of the maximum block size
	// according to the wire protocol.  A separate consensus-specific block size
	// is enforced later that takes into account the network-specific block size
	// and the results of block size votes.  Typically that block size is more
	// restrictive than this one.
	msgBlock := block.MsgBlock()
	serializedSize := msgBlock.SerializeSize()
	if err := checkBlockSizeSanity(int64(serializedSize)); err != nil {
		return false, err
	}

	// As described by the function comment, the ability to determine whether or
	// not the header commitments agenda is active is not guaranteed here.  So,
	// attempt to determine the agenda state from positional data.
	//
	// The positional agenda determination makes use of fixed historical facts
	// which means that it will always resolve to a known state for the main and
	// test networks.
	//
	// For other networks, it may or may not be able to determine the state and
	// that case is handled below.
	//
	// When the agenda state can be definitively determined, validate the header
	// commits to merkle root(s) of the transaction trees using the specific
	// algorithm per the active status and return true to signal that the data
	// is definitively known to be valid.
	const agendaID = chaincfg.VoteIDHeaderCommitments
	agendaInfo, err := b.isAgendaActivePositionalByID(prevNode, agendaID)
	if err != nil {
		return false, err
	}
	if agendaInfo.isValid {
		merkleVariant := mrvOriginal
		if agendaInfo.isActive {
			merkleVariant = mrvDCP0005
		}
		if err := checkMerkleRoots(msgBlock, merkleVariant); err != nil {
			return false, err
		}

		// Mark the block header as having definitively been proven to commit to
		// the data to avoid computing and checking again when processing in the
		// typical case.
		//
		// This must only be set when the agenda state is definitively known.
		//
		// Since the cache is limited in size, it is technically possible that
		// entries that would otherwise be useful are evicted.  The only effect
		// in that case is having to validate the merkle roots again later.
		blockHash := block.Hash()
		b.recentMerkleChecks.Put(*blockHash)

		return true, nil
	}

	// The agenda status could not be definitively determined, so permit both
	// possibilities and allow the contextual checks that happen later to ensure
	// validity for the correct algorithm as determined by the agenda state.
	//
	// The false return indicates the data commitment is not definitively known
	// to be valid.  That is, it is only provisionally valid when the error is
	// nil.
	err = checkMerkleRoots(msgBlock, mrvOriginal)
	if err != nil {
		err = checkMerkleRoots(msgBlock, mrvDCP0005)
	}
	return false, err
}

// checkMerkleRootsContext validates the merkle root(s) in the block header
// match the calculated value(s).
//
// Prior to the activation of the header commitments agenda, the regular
// transaction tree must match the merkle root field and the stake transaction
// tree must match the stake root field.
//
// Conversely, when the header commitments agenda is active, the merkle root
// field of the header is required to be the root of a merkle tree that has the
// individual merkle roots of the two transaction trees as leaves.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) checkMerkleRootsContext(block *wire.MsgBlock, prevNode *blockNode) error {
	// The expected merkle root(s) depend on the state of the header commitments
	// agenda.  An earlier positional check ensures that they match at least one
	// of the possible algorithms.  Ensure they actually match the correct
	// algorithm now that the full context is available to determine the agenda
	// status.
	hdrCmtsActive, err := b.isHeaderCommitmentsAgendaActive(prevNode)
	if err != nil {
		return err
	}
	merkleVariant := mrvOriginal
	if hdrCmtsActive {
		merkleVariant = mrvDCP0005
	}
	return checkMerkleRoots(block, merkleVariant)
}

// checkBlockContext performs several validation checks on the block which
// depend on having the full block data for all of its ancestors available.
// This includes checks which depend on tallying the results of votes, because
// votes are part of the block data.
//
// It should be noted that rule changes that have become buried deep enough
// typically will eventually be transitioned to using well-known activation
// points for efficiency purposes at which point the associated checks no longer
// require having direct access to the historical votes, and therefore may be
// transitioned to checkBlockPositional at that time.  Conversely, any checks in
// that function which become conditional based on the results of a vote will
// necessarily need to be transitioned to this function.
//
// The flags modify the behavior of this function as follows:
//
// BFFastAdd:
//   - Transactions are not checked to see if they are finalized
//   - The included votes, revocations, and treasury spend transactions are
//     not verified to be allowed
//
// The flags are also passed to [BlockChain.checkBlockHeaderContext].  See its
// documentation for how the flags modify its behavior.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) checkBlockContext(block *dcrutil.Block, prevNode *blockNode, flags BehaviorFlags) error {
	// The genesis block is valid by definition.
	if prevNode == nil {
		return nil
	}

	// No need to check the block again when it has already been checked.
	blockHash := block.Hash()
	if b.recentContextChecks.Contains(*blockHash) {
		return nil
	}

	// Perform all block header related validation checks which depend on
	// having the full block data for all of its ancestors available.
	msgBlock := block.MsgBlock()
	header := &msgBlock.Header
	err := b.checkBlockHeaderContext(header, prevNode, flags)
	if err != nil {
		return err
	}

	// The calculated merkle root(s) of the transaction trees must match the
	// associated entries in the header.
	//
	// This check must happen prior to any further checks of the block data to
	// ensure the block data being validated is actually the data for the
	// claimed header.
	//
	// No need to check the merkle roots again when they have already been
	// proven valid.
	if !b.recentMerkleChecks.Contains(*blockHash) {
		if err := b.checkMerkleRootsContext(msgBlock, prevNode); err != nil {
			return err
		}

		// Mark the block header as having been definitively proven to commit to
		// the data to avoid computing and checking the merkle roots again later
		// during block processing.
		b.recentMerkleChecks.Put(*blockHash)
	}

	// Create agenda flags for checking transactions based on which ones are
	// active as of the block being checked.
	checkTxFlags, err := b.determineCheckTxFlags(prevNode)
	if err != nil {
		return err
	}
	isTreasuryEnabled := checkTxFlags.IsTreasuryEnabled()
	isAutoRevocationsEnabled := checkTxFlags.IsAutoRevocationsEnabled()

	// The first transaction in a block's regular tree must be a coinbase.
	if !standalone.IsCoinBaseTx(msgBlock.Transactions[0], isTreasuryEnabled) {
		str := "first transaction in block is not a coinbase"
		return ruleError(ErrFirstTxNotCoinbase, str)
	}

	// The height of this block is one more than the referenced previous block.
	blockHeight := prevNode.height + 1

	// Ensure the coinbase contains the block height encoded in the expected
	// output depending on its version.
	err = checkCoinbaseUniqueHeight(blockHeight, block, isTreasuryEnabled)
	if err != nil {
		return err
	}

	if isTreasuryEnabled {
		// The first transaction in a block's stake tree must be a treasurybase.
		if len(msgBlock.STransactions) == 0 ||
			!standalone.IsTreasuryBase(msgBlock.STransactions[0]) {

			str := "first transaction in stake tree is not a treasurybase"
			return ruleError(ErrFirstTxNotTreasurybase, str)
		}

		// Ensure the treasurybase contains the block height encoded in the
		// expected output.
		err := checkTreasurybaseUniqueHeight(blockHeight, block)
		if err != nil {
			return err
		}
	}

	for txIdx, tx := range msgBlock.Transactions {
		// Perform additional contextual validation checks on each regular
		// transaction.
		err := checkTransactionContext(tx, b.chainParams, checkTxFlags)
		if err != nil {
			return err
		}

		// A block must not have more than one coinbase.
		if txIdx > 0 && standalone.IsCoinBaseTx(tx, isTreasuryEnabled) {
			str := fmt.Sprintf("block contains second coinbase at index %d",
				txIdx)
			return ruleError(ErrMultipleCoinbases, str)
		}

		// A block must not have stake transactions in the regular transaction
		// tree.
		txType := stake.DetermineTxType(tx)
		if txType != stake.TxTypeRegular {
			str := fmt.Sprintf("block contains a stake transaction in the "+
				"regular transaction tree at index %d", txIdx)
			return ruleError(ErrStakeTxInRegularTree, str)
		}
	}

	for txIdx, stx := range msgBlock.STransactions {
		// Perform additional contextual validation checks on each stake
		// transaction.
		err := checkTransactionContext(stx, b.chainParams, checkTxFlags)
		if err != nil {
			return err
		}

		// A block must not have more than one treasurybase when the treasury
		// agenda is active.
		if txIdx > 0 && isTreasuryEnabled && standalone.IsTreasuryBase(stx) {
			str := fmt.Sprintf("block contains second treasurybase at index %d",
				txIdx)
			return ruleError(ErrMultipleTreasurybases, str)
		}
	}

	// Do some preliminary checks on stake transactions and tally how many of
	// each type there are as well as the number of yes votes approving the
	// previous block.
	//
	// Also, in the case the treasury agenda is active and there are one or more
	// treasury spend transactions, keep track of them for use below.
	stakeValidationHeight := uint32(b.chainParams.StakeValidationHeight)
	var totalTickets, totalVotes, totalRevocations int64
	var totalTreasuryAdd, totalTreasurySpend, totalTreasurybase int64
	var totalYesVotes int64
	var treasurySpendTxns []*wire.MsgTx
	for txIdx, stx := range msgBlock.STransactions {
		// A block must not have regular transactions in the stake transaction
		// tree.
		txType := stake.DetermineTxType(stx)
		if txType == stake.TxTypeRegular {
			str := fmt.Sprintf("block contains regular transaction in stake "+
				"transaction tree at index %d", txIdx)
			return ruleError(ErrRegTxInStakeTree, str)
		}

		switch txType {
		case stake.TxTypeSStx:
			totalTickets++

		case stake.TxTypeSSGen:
			totalVotes++

			// All votes in a block must commit to the parent of the block once
			// stake validation height has been reached.
			if header.Height >= stakeValidationHeight {
				votedHash, votedHeight := stake.SSGenBlockVotedOn(stx)
				if (votedHash != header.PrevBlock) || (votedHeight !=
					header.Height-1) {

					str := fmt.Sprintf("vote %s at index %d is for parent "+
						"block %s (height %d) versus expected parent block %s "+
						"(height %d)", stx.TxHash(), txIdx, votedHash,
						votedHeight, header.PrevBlock, header.Height-1)
					return ruleError(ErrVotesOnWrongBlock, str)
				}

				// Tally how many votes approve the previous block for use when
				// validating the header commitment.
				if voteBitsApproveParent(stake.SSGenVoteBits(stx)) {
					totalYesVotes++
				}
			}

		case stake.TxTypeSSRtx:
			totalRevocations++
		}

		// Count treasury-related stake transactions when the agenda is active.
		if isTreasuryEnabled {
			switch txType {
			case stake.TxTypeTAdd:
				totalTreasuryAdd++

			case stake.TxTypeTSpend:
				totalTreasurySpend++
				treasurySpendTxns = append(treasurySpendTxns, stx)

			case stake.TxTypeTreasuryBase:
				totalTreasurybase++
			}
		}
	}

	// A block must not contain more than the maximum allowed number of treasury
	// add transactions.
	if totalTreasuryAdd > MaxTAddsPerBlock {
		str := fmt.Sprintf("block contains %d treasury adds which exceeds the "+
			"maximum allowed amount of %d", totalTreasuryAdd, MaxTAddsPerBlock)
		return ruleError(ErrTooManyTAdds, str)
	}

	// A block must only contain stake transactions of the allowed types.
	//
	// NOTE: This is not possible to hit at the time this comment was written
	// because all transactions which are not specifically one of the recognized
	// stake transaction forms are considered regular transactions and those are
	// rejected above.  However, if a new stake transaction type is added, that
	// implicit condition would no longer hold and therefore an explicit check
	// is performed here.
	numStakeTx := int64(len(msgBlock.STransactions))
	expectedNumStakeTx := totalTickets + totalVotes + totalRevocations +
		totalTreasuryAdd + totalTreasurySpend + totalTreasurybase
	if numStakeTx != expectedNumStakeTx {
		str := fmt.Sprintf("block contains an unexpected number of stake "+
			"transactions (contains %d, expected %d)", numStakeTx,
			expectedNumStakeTx)
		return ruleError(ErrNonstandardStakeTx, str)
	}

	// A block header must commit to the actual number of votes that are in the
	// block.
	if int64(header.Voters) != totalVotes {
		str := fmt.Sprintf("block header commitment to %d votes does not "+
			"match %d contained in the block", header.Voters, totalVotes)
		return ruleError(ErrVotesMismatch, str)
	}

	// A block header must commit to the same previous block acceptance
	// semantics expressed by the votes once stake validation height has been
	// reached.
	if header.Height >= stakeValidationHeight {
		totalNoVotes := totalVotes - totalYesVotes
		headerApproves := headerApprovesParent(header)
		votesApprove := totalYesVotes > totalNoVotes
		if headerApproves != votesApprove {
			str := fmt.Sprintf("block header commitment to previous block "+
				"approval does not match votes (header claims: %v, votes: %v)",
				headerApproves, votesApprove)
			return ruleError(ErrIncongruentVotebit, str)
		}
	}

	// A block must not contain anything other than ticket purchases and
	// treasury transactions (when agenda is enabled) prior to stake validation
	// height.
	if header.Height < stakeValidationHeight {
		numExpected := totalTickets + totalTreasuryAdd + totalTreasurybase
		if int64(len(msgBlock.STransactions)) != numExpected {
			str := fmt.Sprintf("block contains disallowed stake transactions "+
				"before stake validation height %d (total: %d, expected %d)",
				stakeValidationHeight, len(msgBlock.STransactions), numExpected)
			return ruleError(ErrInvalidEarlyStakeTx, str)
		}
	}

	// A block must not contain more than the maximum allowed number of
	// revocations.
	if totalRevocations > maxRevocationsPerBlock {
		str := fmt.Sprintf("block contains %d revocations which exceeds the "+
			"maximum allowed amount of %d", totalRevocations,
			maxRevocationsPerBlock)
		return ruleError(ErrTooManyRevocations, str)
	}

	// A block header must commit to the actual number of revocations that
	// are in the block.
	if int64(header.Revocations) != totalRevocations {
		str := fmt.Sprintf("block header commitment to %d revocations does "+
			"not match %d contained in the block", header.Revocations,
			totalRevocations)
		return ruleError(ErrRevocationsMismatch, str)
	}

	// The number of signature operations must not overflow the accumulator and
	// be less than the maximum allowed per block.
	var totalSigOps uint32
	regularTxns := block.Transactions()
	stakeTxns := block.STransactions()
	allTxns := make([]*dcrutil.Tx, 0, len(regularTxns)+len(stakeTxns))
	allTxns = append(allTxns, regularTxns...)
	allTxns = append(allTxns, stakeTxns...)
	for _, tx := range allTxns {
		msgTx := tx.MsgTx()

		isCoinBase := standalone.IsCoinBaseTx(msgTx, isTreasuryEnabled)
		isSSGen := stake.IsSSGen(msgTx)
		numSigOps, err := countSigOps(tx, isCoinBase, isSSGen, isTreasuryEnabled)
		if err != nil {
			return err
		}

		var ok bool
		totalSigOps, ok = addUnsigned(totalSigOps, numSigOps)
		if !ok {
			str := fmt.Sprintf("tx %v causes block signature operation count "+
				"to overflow", tx.Hash())
			return ruleError(ErrTooManySigOps, str)
		}
		if totalSigOps > MaxSigOpsPerBlock {
			str := fmt.Sprintf("block contains too many signature operations "+
				"- got %v, max %v", totalSigOps, MaxSigOpsPerBlock)
			return ruleError(ErrTooManySigOps, str)
		}
	}

	// A block must not exceed the maximum allowed size as defined by the
	// network parameters and the current status of any consensus votes to
	// change it when serialized.
	maxBlockSize, err := b.maxBlockSize(prevNode)
	if err != nil {
		return err
	}
	serializedSize := int64(block.MsgBlock().Header.Size)
	if serializedSize > maxBlockSize {
		str := fmt.Sprintf("serialized block is too big - got %d, max %d",
			serializedSize, maxBlockSize)
		return ruleError(ErrBlockTooBig, str)
	}

	fastAdd := flags&BFFastAdd == BFFastAdd
	if !fastAdd {
		// Switch to using the past median time of the block prior to the block
		// being checked for all checks related to lock times once the stake
		// vote for the agenda is active.
		blockTime := header.Timestamp
		lnFeaturesActive, err := b.isLNFeaturesAgendaActive(prevNode)
		if err != nil {
			return err
		}
		if lnFeaturesActive {
			blockTime = prevNode.CalcPastMedianTime()
		}

		// Ensure all transactions in the block are finalized.
		for _, tx := range block.Transactions() {
			if !IsFinalizedTransaction(tx, blockHeight, blockTime) {
				str := fmt.Sprintf("block contains unfinalized regular "+
					"transaction %v", tx.Hash())
				return ruleError(ErrUnfinalizedTx, str)
			}
		}
		for _, stx := range block.STransactions() {
			if !IsFinalizedTransaction(stx, blockHeight, blockTime) {
				str := fmt.Sprintf("block contains unfinalized stake "+
					"transaction %v", stx.Hash())
				return ruleError(ErrUnfinalizedTx, str)
			}
		}

		// Ensure that all votes are only for winning tickets and all
		// revocations are actually eligible to be revoked once stake validation
		// height has been reached.
		if header.Height >= stakeValidationHeight {
			parentStakeNode, err := b.fetchStakeNode(prevNode)
			if err != nil {
				return err
			}

			// Create slices of the ticket hashes that votes and revocations are
			// spending in the block.
			ticketsPerBlock := b.chainParams.TicketsPerBlock
			voteTicketHashes := make([]chainhash.Hash, 0, ticketsPerBlock)
			revocationTicketHashes := make([]chainhash.Hash, 0, ticketsPerBlock)
			for _, stx := range block.MsgBlock().STransactions {
				// Append vote ticket hashes.
				if stake.IsSSGen(stx) {
					ticketHash := stx.TxIn[1].PreviousOutPoint.Hash
					voteTicketHashes = append(voteTicketHashes, ticketHash)

					continue
				}

				// Append revocation ticket hashes.
				if stake.IsSSRtx(stx) {
					ticketHash := stx.TxIn[0].PreviousOutPoint.Hash
					revocationTicketHashes = append(revocationTicketHashes, ticketHash)

					continue
				}
			}

			// Validate that all votes and revocations in the block are
			// redeeming tickets according to consensus rules.
			err = checkTicketRedeemers(voteTicketHashes, revocationTicketHashes,
				parentStakeNode.Winners(), parentStakeNode.ExpiringNextBlock(),
				parentStakeNode.ExistsMissedTicket, isAutoRevocationsEnabled)
			if err != nil {
				return err
			}
		}

		// Treasury spend transactions must only be present in blocks that fall
		// on a treasury voting interval (TVI) after a full voting window is
		// possible.  Treasury spend transactions are not allowed before a full
		// voting window is possible since it is not possible for them to have
		// the required number of votes at that point.
		//
		// Also, blocks 0 and 1 are special, so they must be exempted.
		if isTreasuryEnabled && blockHeight > 1 {
			tvi := b.chainParams.TreasuryVoteInterval
			isTVI := standalone.IsTreasuryVoteInterval(uint64(blockHeight), tvi)
			if !isTVI && len(treasurySpendTxns) != 0 {
				tx := treasurySpendTxns[0]
				curHeight := uint64(blockHeight)
				nextTVI := curHeight + (tvi - (curHeight % tvi))
				str := fmt.Sprintf("block contains treasury spend %s while "+
					"not on a treasury vote interval (block height: %d, next "+
					"TVI: %d)", tx.TxHash(), blockHeight, nextTVI)
				return ruleError(ErrNotTVI, str)
			}

			if isTVI {
				minRequiredExpiry := 2 + uint64(stakeValidationHeight) +
					tvi*b.chainParams.TreasuryVoteIntervalMultiplier
				for _, tx := range treasurySpendTxns {
					if uint64(tx.Expiry) < minRequiredExpiry {
						str := fmt.Sprintf("block contains treasury spend "+
							"transaction %s before a full voting window is "+
							"possible (height: %d, expiry: %d, min required "+
							"expiry: %d)", tx.TxHash(), blockHeight, tx.Expiry,
							minRequiredExpiry)
						return ruleError(ErrInvalidTVoteWindow, str)
					}
				}
			}
		}
	}

	return nil
}

// checkDupTxs ensures blocks do not contain duplicate transactions which
// 'overwrite' older transactions that are not fully spent.  This prevents an
// attack where a coinbase and all of its dependent transactions could be
// duplicated to effectively revert the overwritten transactions to a single
// confirmation thereby making them vulnerable to a double spend.
//
// For more details, see https://en.bitcoin.it/wiki/BIP_0030 and
// http://r6.ca/blog/20120206T005236Z.html.
//
// Decred: Check the stake transactions to make sure they don't have this txid
// too.
func (b *BlockChain) checkDupTxs(txSet []*dcrutil.Tx, view *UtxoViewpoint, tree int8) error {
	if !checkForDuplicateHashes {
		return nil
	}

	// Fetch utxos for all of the transaction outputs in this block.
	// Typically, there will not be any utxos for any of the outputs.
	filteredSet := make(ViewFilteredSet)
	for _, tx := range txSet {
		outpoint := wire.OutPoint{Hash: *tx.Hash(), Tree: tree}
		for txOutIdx := range tx.MsgTx().TxOut {
			outpoint.Index = uint32(txOutIdx)
			filteredSet.add(view, &outpoint)
		}
	}
	err := view.fetchUtxosMain(filteredSet)
	if err != nil {
		return err
	}

	// Duplicate transaction outputs are only allowed if the previous
	// transaction output is spent.
	for _, tx := range txSet {
		outpoint := wire.OutPoint{Hash: *tx.Hash(), Tree: tree}
		for txOutIdx := range tx.MsgTx().TxOut {
			outpoint.Index = uint32(txOutIdx)
			entry := view.LookupEntry(outpoint)
			if entry != nil && !entry.IsSpent() {
				str := fmt.Sprintf("tried to overwrite transaction output %v "+
					"at block height %d that is not spent",
					outpoint, entry.BlockHeight())
				return ruleError(ErrOverwriteTx, str)
			}
		}
	}

	return nil
}

// extractStakePubKeyHash extracts a pubkey hash from the passed public key
// script if it is a standard pay-to-pubkey-hash script tagged with the provided
// stake opcode.  It will return nil otherwise.
func extractStakePubKeyHash(script []byte, stakeOpcode byte) []byte {
	if len(script) == 26 &&
		script[0] == stakeOpcode &&
		script[1] == txscript.OP_DUP &&
		script[2] == txscript.OP_HASH160 &&
		script[3] == txscript.OP_DATA_20 &&
		script[24] == txscript.OP_EQUALVERIFY &&
		script[25] == txscript.OP_CHECKSIG {

		return script[4:24]
	}

	return nil
}

// isStakePubKeyHash returns whether or not the passed public key script is a
// standard pay-to-pubkey-hash script tagged with the provided stake opcode.
func isStakePubKeyHash(script []byte, stakeOpcode byte) bool {
	return extractStakePubKeyHash(script, stakeOpcode) != nil
}

// extractStakeScriptHash extracts a script hash from the passed public key
// script if it is a standard pay-to-script-hash script tagged with the provided
// stake opcode.  It will return nil otherwise.
func extractStakeScriptHash(script []byte, stakeOpcode byte) []byte {
	if len(script) == 24 &&
		script[0] == stakeOpcode &&
		script[1] == txscript.OP_HASH160 &&
		script[2] == txscript.OP_DATA_20 &&
		script[23] == txscript.OP_EQUAL {

		return script[3:23]
	}

	return nil
}

// isStakeScriptHash returns whether or not the passed public key script is a
// standard pay-to-script-hash script tagged with the provided stake opcode.
func isStakeScriptHash(script []byte, stakeOpcode byte) bool {
	return extractStakeScriptHash(script, stakeOpcode) != nil
}

// isAllowedTicketInputScriptForm returns whether or not the passed public key
// script is one of the allowed forms for a ticket input.
func isAllowedTicketInputScriptForm(script []byte) bool {
	return isPubKeyHash(script) || isScriptHash(script) ||
		isStakePubKeyHash(script, txscript.OP_SSGEN) ||
		isStakeScriptHash(script, txscript.OP_SSGEN) ||
		isStakePubKeyHash(script, txscript.OP_SSRTX) ||
		isStakeScriptHash(script, txscript.OP_SSRTX) ||
		isStakePubKeyHash(script, txscript.OP_SSTXCHANGE) ||
		isStakeScriptHash(script, txscript.OP_SSTXCHANGE)
}

// extractTicketCommitAmount extracts and decodes the amount from a ticket
// output commitment script.
//
// NOTE: The caller MUST have already determined that the provided script is
// a commitment output script or the function may panic.
func extractTicketCommitAmount(script []byte) int64 {
	// Extract the encoded amount from the commitment output associated with
	// the input.  The MSB of the encoded amount specifies if the output is
	// P2SH, so it must be cleared to get the decoded amount.
	amtBytes := script[commitAmountStartIdx:commitAmountEndIdx]
	amtEncoded := binary.LittleEndian.Uint64(amtBytes)
	return int64(amtEncoded & ^commitP2SHFlag)
}

// checkTicketPurchaseInputs performs a series of checks on the inputs to a
// ticket purchase transaction.  An example of some of the checks include
// verifying all inputs exist, ensuring the input type requirements are met,
// and validating the output commitments coincide with the inputs.
//
// NOTE: The caller MUST have already determined that the provided transaction
// is a ticket purchase.
func checkTicketPurchaseInputs(msgTx *wire.MsgTx, view *UtxoViewpoint) error {
	// Assert there are two outputs for each input to the ticket as well as the
	// additional voting rights output.
	if (len(msgTx.TxIn)*2 + 1) != len(msgTx.TxOut) {
		panicf("attempt to check ticket purchase inputs on tx %s which does "+
			"not appear to be a ticket purchase (%d inputs, %d outputs)",
			msgTx.TxHash(), len(msgTx.TxIn), len(msgTx.TxOut))
	}

	for txInIdx := 0; txInIdx < len(msgTx.TxIn); txInIdx++ {
		txIn := msgTx.TxIn[txInIdx]
		entry := view.LookupEntry(txIn.PreviousOutPoint)
		if entry == nil || entry.IsSpent() {
			str := fmt.Sprintf("output %v referenced from transaction %s:%d "+
				"either does not exist or has already been spent",
				txIn.PreviousOutPoint, msgTx.TxHash(), txInIdx)
			return ruleError(ErrMissingTxOut, str)
		}

		// Ensure the output being spent is one of the allowed script forms.  In
		// particular, the allowed forms are pay-to-pubkey-hash and
		// pay-to-script-hash either in the standard form (without a stake
		// opcode) or their stake-tagged variant (with a stake opcode).
		pkScriptVer := entry.ScriptVersion()
		if pkScriptVer != 0 {
			str := fmt.Sprintf("output %v script version %d referenced by "+
				"ticket %s:%d is not supported", txIn.PreviousOutPoint,
				pkScriptVer, msgTx.TxHash(), txInIdx)
			return ruleError(ErrTicketInputScript, str)
		}
		pkScript := entry.PkScript()
		if !isAllowedTicketInputScriptForm(pkScript) {
			str := fmt.Sprintf("output %v referenced from ticket %s:%d "+
				"is not pay-to-pubkey-hash or pay-to-script-hash (script: %x)",
				txIn.PreviousOutPoint, msgTx.TxHash(), txInIdx, pkScript)
			return ruleError(ErrTicketInputScript, str)
		}

		// Extract the amount from the commitment output associated with the
		// input and ensure it matches the expected amount calculated from the
		// actual input amount and change.
		commitmentOutIdx := txInIdx*2 + 1
		commitmentScript := msgTx.TxOut[commitmentOutIdx].PkScript
		commitmentAmount := extractTicketCommitAmount(commitmentScript)
		inputAmount := entry.Amount()
		change := msgTx.TxOut[commitmentOutIdx+1].Value
		adjustedAmount := commitmentAmount + change
		if adjustedAmount != inputAmount {
			str := fmt.Sprintf("ticket output %d pays a different amount than "+
				"the associated input %d (input: %v, commitment: %v, change: "+
				"%v)", commitmentOutIdx, txInIdx, inputAmount, commitmentAmount,
				change)
			return ruleError(ErrTicketCommitment, str)
		}
	}

	return nil
}

// isStakeSubmission returns whether or not the passed public key script is a
// standard pay-to-script-hash or pay-to-script-hash script tagged with the
// stake submission opcode.
func isStakeSubmission(script []byte) bool {
	return isStakePubKeyHash(script, txscript.OP_SSTX) ||
		isStakeScriptHash(script, txscript.OP_SSTX)
}

// extractTicketCommitHash extracts the commitment hash from a ticket output
// commitment script.
//
// NOTE: The caller MUST have already determined that the provided script is
// a commitment output script or the function may panic.
func extractTicketCommitHash(script []byte) []byte {
	return script[commitHashStartIdx:commitHashEndIdx]
}

// isTicketCommitP2SH returns whether or not the passed ticket output commitment
// script commits to a hash which represents a pay-to-script-hash output.  When
// false, it commits to a hash which represents a pay-to-pubkey-hash output.
//
// NOTE: The caller MUST have already determined that the provided script is
// a commitment output script or the function may panic.
func isTicketCommitP2SH(script []byte) bool {
	// The MSB of the encoded amount specifies if the output is P2SH.  Since
	// it is encoded with little endian, the MSB is in final byte in the encoded
	// amount.
	//
	// This is a faster equivalent of:
	//
	//	amtBytes := script[commitAmountStartIdx:commitAmountEndIdx]
	//	amtEncoded := binary.LittleEndian.Uint64(amtBytes)
	//	return (amtEncoded & commitP2SHFlag) != 0
	//
	return script[commitAmountEndIdx-1]&0x80 != 0
}

// calcTicketReturnAmounts calculates the required amounts to return from a
// ticket for the given original contribution amounts, the price the ticket was
// purchased for, and the vote subsidy (if any) to include.
//
// Since multiple inputs can be used to purchase a ticket, each one contributes
// a portion of the overall ticket purchase, including the transaction fee.
// Thus, when claiming the ticket, either due to it being selected to vote, or
// being revoked, each output must receive the same proportion of the total
// amount returned.
//
// After the original contribution amounts are evenly distributed to each
// output, there may be a remainder left over of 1 to numOutputs - 1 atoms.  For
// votes, this remainder ends up as part of the transaction fee.  If the
// automatic ticket revocations agenda is NOT active, then this is the same for
// revocations and the remainder ends up as part of the transaction fee.  If the
// automatic ticket revocations agenda IS active, then for revocations each atom
// in the remainder is added to an output index that is selected in a uniformly
// random manner, where Hash256PRNG seeded with the previous header bytes is
// used for the deterministic pseudorandom selection.
//
// The vote subsidy must be 0 for revocations since, unlike votes, they do not
// produce any additional subsidy.
func calcTicketReturnAmounts(ticketOuts []*stake.MinimalOutput,
	ticketPurchaseAmount, voteSubsidy int64, prevHeaderBytes []byte, isVote,
	isAutoRevocationsEnabled bool) []int64 {

	// Make an initial pass over the ticket commitments to calculate the overall
	// contribution sum.  This is necessary because the output amounts are
	// required to be scaled to maintain the same proportions as the original
	// contributions to the ticket, and the overall contribution sum is needed
	// to calculate those proportions.
	//
	// The calculations also require more than 64-bits, so convert it to a big
	// integer here to avoid multiple conversions later.
	var contributionSum int64
	for i := 1; i < len(ticketOuts); i += 2 {
		contributionSum += extractTicketCommitAmount(ticketOuts[i].PkScript)
	}
	contributionSumBig := big.NewInt(contributionSum)

	// Create a slice for the return amounts.
	numReturnAmounts := uint32((len(ticketOuts) - 1) / 2)
	returnAmounts := make([]int64, numReturnAmounts)

	// Calculate the return amounts and track the total return amount.
	totalOutputAmt := ticketPurchaseAmount + voteSubsidy
	totalOutputAmtBig := big.NewInt(totalOutputAmt)
	totalReturnAmount := int64(0)
	for i := 0; i < len(returnAmounts); i++ {
		// This is effectively equivalent to:
		//
		//                  total output amount
		// return amount =  ------------------- * contribution amount
		//                  total contributions
		//
		// However, in order to avoid floating point math, it uses 64.32 fixed
		// point integer division to perform:
		//
		//                   --                                              --
		//                  | total output amount * contribution amount * 2^32 |
		//                  | ------------------------------------------------ |
		// return amount =  |                total contributions               |
		//                   --                                              --
		//                  ----------------------------------------------------
		//                                        2^32
		//
		ticketOut := ticketOuts[i*2+1]
		returnAmtBig := big.NewInt(extractTicketCommitAmount(ticketOut.PkScript))
		returnAmtBig.Mul(returnAmtBig, totalOutputAmtBig)
		returnAmtBig.Lsh(returnAmtBig, 32)
		returnAmtBig.Div(returnAmtBig, contributionSumBig)
		returnAmtBig.Rsh(returnAmtBig, 32)
		returnAmounts[i] = returnAmtBig.Int64()

		// Add to the total return amount.
		totalReturnAmount += returnAmounts[i]
	}

	// At this point, the original contribution amounts have been evenly
	// distributed to each output.
	//
	// For votes, return now and any remainder left over will become part of the
	// transaction fee.
	if isVote {
		return returnAmounts
	}

	// For revocations, if the automatic ticket revocations agenda is active,
	// and there is a remainder after distributing the returns, then select a
	// uniformly pseudorandom output index to receive each remaining atom.
	if isAutoRevocationsEnabled && totalReturnAmount < totalOutputAmt {
		remainder := totalOutputAmt - totalReturnAmount
		prng := stake.NewHash256PRNG(prevHeaderBytes)
		for i := int64(0); i < remainder; i++ {
			returnIndex := prng.UniformRandom(numReturnAmounts)
			returnAmounts[returnIndex]++
		}
	}

	return returnAmounts
}

// extractTicketCommitFeeLimits extracts the encoded fee limits from a ticket
// output commitment script.
//
// NOTE: The caller MUST have already determined that the provided script is
// a commitment output script or the function may panic.
func extractTicketCommitFeeLimits(script []byte) uint16 {
	encodedLimits := script[commitFeeLimitStartIdx:commitFeeLimitEndIdx]
	return binary.LittleEndian.Uint16(encodedLimits)
}

// checkTicketSubmissionInput ensures the provided unspent transaction output is
// a supported ticket submission output in terms of the script version and type
// as well as ensuring the transaction that houses the output is a ticket.
//
// Note that the returned error is not a RuleError, so the it is up to the
// caller convert it accordingly.
func checkTicketSubmissionInput(ticketUtxo *UtxoEntry) error {
	submissionScriptVer := ticketUtxo.ScriptVersion()
	if submissionScriptVer != 0 {
		return fmt.Errorf("script version %d is not supported",
			submissionScriptVer)
	}
	submissionScript := ticketUtxo.PkScript()
	if !isStakeSubmission(submissionScript) {
		return fmt.Errorf("not a supported stake submission script (script: "+
			"%x)", submissionScript)
	}

	// Ensure the referenced output is from a ticket.  This also proves the form
	// of the transaction and its outputs are as expected so subsequent code is
	// able to avoid a lot of additional overhead rechecking things.
	if ticketUtxo.TransactionType() != stake.TxTypeSStx {
		return fmt.Errorf("not a submission script")
	}

	return nil
}

// checkTicketRedeemerCommitments ensures the outputs of the provided
// transaction, which MUST be either a vote or revocation, adhere to the
// commitments in the provided ticket outputs.  The vote subsidy MUST be zero
// for revocations since they do not produce any additional subsidy.
//
// NOTE: This is only intended to be a helper to refactor out common code from
// checkVoteInputs and checkRevocationInputs.
func checkTicketRedeemerCommitments(ticketHash *chainhash.Hash,
	ticketOuts []*stake.MinimalOutput, msgTx *wire.MsgTx, isVote bool,
	voteSubsidy int64, prevHeader *wire.BlockHeader, isTreasuryEnabled,
	isAutoRevocationsEnabled bool) error {

	// The outputs that satisfy the commitments of the ticket start at offset
	// 2 for votes while they start at 0 for revocations.  Also, the payments
	// must be tagged with the appropriate stake opcode depending on whether it
	// is a vote or a revocation.  Finally, the fee limits in the original
	// ticket commitment differ for votes and revocations, so choose the correct
	// bit flag and mask accordingly.
	startIdx := 2
	reqStakeOpcode := byte(txscript.OP_SSGEN)
	hasFeeLimitFlag := uint16(stake.SStxVoteFractionFlag)
	feeLimitMask := uint16(stake.SStxVoteReturnFractionMask)
	var feeLimitShift uint16
	if !isVote {
		startIdx = 0
		reqStakeOpcode = txscript.OP_SSRTX
		hasFeeLimitFlag = stake.SStxRevFractionFlag
		feeLimitMask = stake.SStxRevReturnFractionMask
		feeLimitShift = stake.SStxRevReturnFractionShift
	}
	ticketPaidAmt := ticketOuts[submissionOutputIdx].Value

	// Get the previous header bytes.
	prevHeaderBytes, err := prevHeader.Bytes()
	if err != nil {
		str := fmt.Sprintf("failed to serialize header for block %v",
			prevHeader.BlockHash())
		return ruleError(ErrSerializeHeader, str)
	}

	// Calculate the expected output amounts.
	expectedOutAmts := calcTicketReturnAmounts(ticketOuts, ticketPaidAmt,
		voteSubsidy, prevHeaderBytes, isVote, isAutoRevocationsEnabled)

	// If treasury is enabled and we have a vote then we need to subtract
	// one from the length of TxOut slice.
	var extra int
	if isTreasuryEnabled {
		tvt, _ := stake.CheckSSGenVotes(msgTx)
		if tvt != nil {
			extra = 1
		}
	}

	for txOutIdx := startIdx; txOutIdx < len(msgTx.TxOut)-extra; txOutIdx++ {
		// Ensure the output is paying to the address and type specified by the
		// original commitment in the ticket and is a version 0 script.
		//
		// Note that this specifically limits the types of allowed outputs to
		// P2PKH and P2SH, since the original commitment has the same
		// limitation.
		txOut := msgTx.TxOut[txOutIdx]
		if txOut.Version != 0 {
			str := fmt.Sprintf("output %s:%d script version %d is not "+
				"supported", msgTx.TxHash(), txOutIdx, txOut.Version)
			return ruleError(ErrBadPayeeScriptVersion, str)
		}

		commitmentOutIdx := (txOutIdx-startIdx)*2 + 1
		commitmentScript := ticketOuts[commitmentOutIdx].PkScript
		var paymentHash []byte
		if isTicketCommitP2SH(commitmentScript) {
			paymentHash = extractStakeScriptHash(txOut.PkScript, reqStakeOpcode)
			if paymentHash == nil {
				str := fmt.Sprintf("output %s:%d payment script type is not "+
					"pay-to-script-hash as required by ticket output "+
					"commitment %s:%d", msgTx.TxHash(), txOutIdx, ticketHash,
					commitmentOutIdx)
				return ruleError(ErrBadPayeeScriptType, str)
			}
		} else {
			paymentHash = extractStakePubKeyHash(txOut.PkScript, reqStakeOpcode)
			if paymentHash == nil {
				str := fmt.Sprintf("output %s:%d payment script type is not "+
					"pay-to-pubkey-hash as required by ticket output "+
					"commitment %s:%d", msgTx.TxHash(), txOutIdx, ticketHash,
					commitmentOutIdx)
				return ruleError(ErrBadPayeeScriptType, str)
			}
		}
		commitmentHash := extractTicketCommitHash(commitmentScript)
		if !bytes.Equal(paymentHash, commitmentHash) {
			str := fmt.Sprintf("output %s:%d does not pay to the hash "+
				"specified by ticket output commitment %s:%d (ticket commits "+
				"to %x, output pays %x)", msgTx.TxHash(), txOutIdx, ticketHash,
				commitmentOutIdx, commitmentHash, paymentHash)
			return ruleError(ErrMismatchedPayeeHash, str)
		}

		// Determine the fee limit that is imposed.  If the transaction is a
		// revocation, the version is greater than or equal to 2, and the
		// automatic ticket revocation agenda is active, then the fee MUST be
		// zero.  Otherwise, the encoded fee limit from the ticket output
		// commitment script should be used.
		var feeLimitsEncoded uint16
		var hasFeeLimit bool
		if isVote || !isAutoRevocationsEnabled ||
			msgTx.Version < stake.TxVersionAutoRevocations {

			feeLimitsEncoded = extractTicketCommitFeeLimits(commitmentScript)
			hasFeeLimit = feeLimitsEncoded&hasFeeLimitFlag != 0
		}

		// Ensure the amount paid adheres to the commitment while taking into
		// account any fee limits that might be imposed.  The output amount must
		// exactly match the calculated amount when not encumbered with a
		// fee limit.  On the other hand, when it is encumbered, it must be
		// between the minimum amount imposed by the fee limit and the
		// calculated amount.
		expectedOutAmt := expectedOutAmts[txOutIdx-startIdx]
		if !hasFeeLimit {
			// The output amount must exactly match the calculated amount when
			// not encumbered with a fee limit.
			if txOut.Value != expectedOutAmt {
				str := fmt.Sprintf("output %s:%d does not pay the expected "+
					"amount per ticket output commitment %s:%d (expected %d, "+
					"output pays %d)", msgTx.TxHash(), txOutIdx, ticketHash,
					commitmentOutIdx, expectedOutAmt, txOut.Value)
				return ruleError(ErrBadPayeeValue, str)
			}
		} else {
			// Calculate the minimum allowed amount based on the fee limit.
			//
			// Notice that, since the fee limit is in terms of a log2 value, and
			// amounts are int64, anything greater than or equal to 63 is
			// interpreted to mean allow spending the entire amount as a fee.
			// This allows fast left shifts to be used to calculate the fee
			// limit while preventing degenerate cases such as negative numbers
			// for 63.
			var amtLimitLow int64
			feeLimitLog2 := (feeLimitsEncoded & feeLimitMask) >> feeLimitShift
			if feeLimitLog2 < 63 {
				feeLimit := int64(1 << uint64(feeLimitLog2))
				if feeLimit < expectedOutAmt {
					amtLimitLow = expectedOutAmt - feeLimit
				}
			}

			// The output must not be less than the minimum amount.
			if txOut.Value < amtLimitLow {
				str := fmt.Sprintf("output %s:%d pays less than the expected "+
					"expected amount per ticket output commitment %s:%d "+
					"(lowest allowed %d, output pays %d)", msgTx.TxHash(),
					txOutIdx, ticketHash, commitmentOutIdx, amtLimitLow,
					txOut.Value)
				return ruleError(ErrBadPayeeValue, str)
			}

			// The output must not be more than the expected amount.
			if txOut.Value > expectedOutAmt {
				str := fmt.Sprintf("output %s:%d pays more than the expected "+
					"amount per ticket output commitment %s:%d (expected %d, "+
					"output pays %d)", msgTx.TxHash(), txOutIdx, ticketHash,
					commitmentOutIdx, expectedOutAmt, txOut.Value)
				return ruleError(ErrBadPayeeValue, str)
			}
		}
	}

	return nil
}

// checkVoteInputs performs a series of checks on the inputs to a vote
// transaction.  An example of some of the checks include verifying the
// referenced ticket exists, the stakebase input commits to correct subsidy,
// the output amounts adhere to the commitments of the referenced ticket, and
// the ticket maturity requirements are met.
//
// NOTE: The caller MUST have already determined that the provided transaction
// is a vote.
func checkVoteInputs(subsidyCache *standalone.SubsidyCache, tx *dcrutil.Tx,
	txHeight int64, view *UtxoViewpoint, params *chaincfg.Params,
	prevHeader *wire.BlockHeader, isTreasuryEnabled,
	isAutoRevocationsEnabled bool,
	subsidySplitVariant standalone.SubsidySplitVariant) error {

	ticketMaturity := int64(params.TicketMaturity)
	voteHash := tx.Hash()
	msgTx := tx.MsgTx()

	// Calculate the theoretical stake vote subsidy by extracting the vote
	// height.
	//
	// WARNING: This really should be calculating the subsidy based on the
	// height of the block the vote is contained in as opposed to the block it
	// is voting on.  Unfortunately, this is now part of consensus, so changing
	// it requires a hard fork vote.
	_, heightVotingOn := stake.SSGenBlockVotedOn(msgTx)
	voteSubsidy := subsidyCache.CalcStakeVoteSubsidyV3(int64(heightVotingOn),
		subsidySplitVariant)

	// The input amount specified by the stakebase must commit to the subsidy
	// generated by the vote.
	stakebase := msgTx.TxIn[0]
	if stakebase.ValueIn != voteSubsidy {
		str := fmt.Sprintf("vote subsidy input value of %v is not %v",
			stakebase.ValueIn, voteSubsidy)
		return ruleError(ErrBadStakebaseAmountIn, str)
	}

	// The second input to a vote must be the first output of the ticket the
	// vote is associated with.
	const ticketInIdx = 1
	ticketIn := msgTx.TxIn[ticketInIdx]
	if ticketIn.PreviousOutPoint.Index != submissionOutputIdx {
		str := fmt.Sprintf("vote %s:%d references output %d instead of the "+
			"first output", voteHash, ticketInIdx,
			ticketIn.PreviousOutPoint.Index)
		return ruleError(ErrInvalidVoteInput, str)
	}

	// Ensure the referenced ticket is available.
	ticketHash := &ticketIn.PreviousOutPoint.Hash
	ticketUtxo := view.LookupEntry(ticketIn.PreviousOutPoint)
	if ticketUtxo == nil || ticketUtxo.IsSpent() {
		str := fmt.Sprintf("ticket output %v referenced by vote %s:%d either "+
			"does not exist or has already been spent",
			ticketIn.PreviousOutPoint, voteHash, ticketInIdx)
		return ruleError(ErrMissingTxOut, str)
	}

	// Ensure the referenced transaction output is a supported ticket submission
	// output in terms of the script version and type as well as ensuring the
	// transaction that houses the output is a ticket.  This also proves the
	// form of the transaction and its outputs are as expected so subsequent
	// code is able to avoid a lot of additional overhead rechecking things.
	if err := checkTicketSubmissionInput(ticketUtxo); err != nil {
		str := fmt.Sprintf("output %v referenced by vote %s:%d consensus "+
			"violation: %s", ticketIn.PreviousOutPoint, voteHash, ticketInIdx,
			err.Error())
		return ruleError(ErrInvalidVoteInput, str)
	}

	// Ensure the vote is not spending a ticket which has not yet reached the
	// required ticket maturity.
	//
	// NOTE: A ticket stake submission (OP_SSTX tagged output) can only be spent
	// in the block AFTER the entire ticket maturity has passed, hence the +1.
	originHeight := ticketUtxo.BlockHeight()
	blocksSincePrev := txHeight - originHeight
	if blocksSincePrev < ticketMaturity+1 {
		str := fmt.Sprintf("tried to spend ticket output from transaction "+
			"%v from height %d at height %d before required ticket maturity "+
			"of %d+1 blocks", ticketHash, originHeight, txHeight,
			ticketMaturity)
		return ruleError(ErrImmatureTicketSpend, str)
	}

	ticketOuts := ticketUtxo.TicketMinimalOutputs()
	if len(ticketOuts) == 0 {
		panicf("missing extra stake data for ticket %v -- probable database "+
			"corruption", ticketHash)
	}

	// Ensure the number of payment outputs matches the number of commitments
	// made by the associated ticket.
	//
	// The vote transaction outputs must consist of an OP_RETURN output that
	// indicates the block being voted on, an OP_RETURN with the user-provided
	// vote bits, and an output that corresponds to every commitment output in
	// the ticket associated with the vote.  The associated ticket outputs
	// consist of a stake submission output, and two outputs for each payment
	// commitment such that the first one of the pair is a commitment amount and
	// the second one is the amount of change sent back to the contributor to
	// the ticket based on their original funding amount.
	var extra int
	if isTreasuryEnabled {
		// If we have votes we need to subtract them from the next
		// check.
		tvt, _ := stake.CheckSSGenVotes(msgTx)
		if tvt != nil {
			extra = 1
		}
	}

	numVotePayments := len(msgTx.TxOut) - 2 - extra
	if numVotePayments*2 != len(ticketOuts)-1 {
		str := fmt.Sprintf("vote %s makes %d payments when input ticket %s "+
			"has %d commitments", voteHash, numVotePayments, ticketHash,
			len(ticketOuts)-1)
		return ruleError(ErrBadNumPayees, str)
	}

	// Ensure the outputs adhere to the ticket commitments.
	return checkTicketRedeemerCommitments(ticketHash, ticketOuts, msgTx,
		true, voteSubsidy, prevHeader, isTreasuryEnabled,
		isAutoRevocationsEnabled)
}

// checkRevocationInputs performs a series of checks on the inputs to a
// revocation transaction.  An example of some of the checks include verifying
// the referenced ticket exists, the output amounts adhere to the commitments of
// the ticket, and the ticket maturity requirements are met.
//
// NOTE: The caller MUST have already determined that the provided transaction
// is a revocation.
func checkRevocationInputs(tx *dcrutil.Tx, txHeight int64, view *UtxoViewpoint,
	params *chaincfg.Params, prevHeader *wire.BlockHeader, isTreasuryEnabled,
	isAutoRevocationsEnabled bool) error {

	ticketMaturity := int64(params.TicketMaturity)
	revokeHash := tx.Hash()
	msgTx := tx.MsgTx()

	// The first input to a revocation must be the first output of the ticket
	// the revocation is associated with.
	const ticketInIdx = 0
	ticketIn := msgTx.TxIn[ticketInIdx]
	if ticketIn.PreviousOutPoint.Index != submissionOutputIdx {
		str := fmt.Sprintf("revocation %s:%d references output %d instead of "+
			"the first output", revokeHash, ticketInIdx,
			ticketIn.PreviousOutPoint.Index)
		return ruleError(ErrInvalidRevokeInput, str)
	}

	// Ensure the referenced ticket is available.
	ticketHash := &ticketIn.PreviousOutPoint.Hash
	ticketUtxo := view.LookupEntry(ticketIn.PreviousOutPoint)
	if ticketUtxo == nil || ticketUtxo.IsSpent() {
		str := fmt.Sprintf("ticket output %v referenced from revocation %s:%d "+
			"either does not exist or has already been spent",
			ticketIn.PreviousOutPoint, revokeHash, ticketInIdx)
		return ruleError(ErrMissingTxOut, str)
	}

	// Ensure the referenced transaction output is a supported ticket submission
	// output in terms of the script version and type as well as ensuring the
	// transaction that houses the output is a ticket.  This also proves the
	// form of the transaction and its outputs are as expected so subsequent
	// code is able to avoid a lot of additional overhead rechecking things.
	if err := checkTicketSubmissionInput(ticketUtxo); err != nil {
		str := fmt.Sprintf("output %v referenced by revocation %s:%d consensus "+
			"violation: %s", ticketIn.PreviousOutPoint, revokeHash, ticketInIdx,
			err.Error())
		return ruleError(ErrInvalidRevokeInput, str)
	}

	// Ensure the revocation is not spending a ticket which has not yet reached
	// the required ticket maturity.
	//
	// NOTE: A ticket stake submission (OP_SSTX tagged output) can only be spent
	// in the block AFTER the entire ticket maturity has passed, and, in order
	// to be revoked, the ticket must have been missed which can't possibly
	// happen for another block after that, hence the +2.  However, if the
	// automatic ticket revocations agenda is active, +1 is used since
	// revocations are allowed (and in fact, are required) in the block in which
	// the ticket is missed or expired.
	originHeight := ticketUtxo.BlockHeight()
	blocksSincePrev := txHeight - originHeight
	revocationAdditionalMaturity := int64(2)
	if isAutoRevocationsEnabled {
		revocationAdditionalMaturity = 1
	}

	if blocksSincePrev < ticketMaturity+revocationAdditionalMaturity {
		str := fmt.Sprintf("tried to spend ticket output from transaction "+
			"%v from height %d at height %d before required ticket maturity "+
			"of %d+%d blocks", ticketHash, originHeight, txHeight,
			ticketMaturity, revocationAdditionalMaturity)
		return ruleError(ErrImmatureTicketSpend, str)
	}

	ticketOuts := ticketUtxo.TicketMinimalOutputs()
	if len(ticketOuts) == 0 {
		panicf("missing extra stake data for ticket %v -- probable database "+
			"corruption", ticketHash)
	}

	// Ensure the number of payment outputs matches the number of commitments
	// made by the associated ticket.
	//
	// The revocation transaction outputs must consist of an output that
	// corresponds to every commitment output in the ticket associated with the
	// revocation.  The associated ticket outputs consist of a stake submission
	// output, and two outputs for each payment commitment such that the first
	// one of the pair is a commitment amount and the second one is the amount
	// of change sent back to the contributor to the ticket based on their
	// original funding amount.
	numRevocationPayments := len(msgTx.TxOut)
	if numRevocationPayments*2 != len(ticketOuts)-1 {
		str := fmt.Sprintf("revocation %s makes %d payments when input ticket "+
			"%s has %d commitments", revokeHash, numRevocationPayments,
			ticketHash, len(ticketOuts)-1)
		return ruleError(ErrBadNumPayees, str)
	}

	// Ensure the outputs adhere to the ticket commitments.  Zero is passed for
	// the vote subsidy since revocations do not produce any subsidy.
	return checkTicketRedeemerCommitments(ticketHash, ticketOuts, msgTx,
		false, 0, prevHeader, isTreasuryEnabled, isAutoRevocationsEnabled)
}

// extractTreasurySpendCommitAmount extracts and decodes the amount from a
// treasury spend output commitment script.
//
// NOTE: The caller MUST have already determined that the provided script is the
// script from the first output of a treasury spend and that the script is well
// formed as required or the function may panic.
func extractTreasurySpendCommitAmount(script []byte) int64 {
	// A treasury spend commitment output is an OP_RETURN script with a 32-byte
	// data push that consists of an 8-byte little-endian amount to commit to
	// and a 24-byte random value.  Thus, 1 byte for the OP_RETURN + 1 byte for
	// the data push means the encoded amount is at offset 2.
	const startIdx = 2
	const endIdx = startIdx + 8
	encodedValue := script[startIdx:endIdx]
	return int64(binary.LittleEndian.Uint64(encodedValue))
}

// checkTreasurySpendInputs performs a series of checks on the inputs to a
// treasury spend transaction.  An example of some of the checks include
// verifying the input values are sane and the spend amount commitment in the
// first output matches the input amount.
//
// NOTE: The caller MUST have already determined that the provided transaction
// is a treasury spend or the function may panic.
func checkTreasurySpendInputs(msgTx *wire.MsgTx) error {
	// Assert there is at least one input and one output.
	if len(msgTx.TxIn) < 1 || len(msgTx.TxOut) < 1 {
		panicf("attempt to check treasury spend inputs on tx %s which does "+
			"not appear to be a treasury spend (%d inputs, %d outputs)",
			msgTx.TxHash(), len(msgTx.TxIn), len(msgTx.TxOut))
	}

	// Ensure all input amounts are sane.  This is only a fast check for
	// obviously invalid values.  The expenditure policy is enforced separately.
	for _, txIn := range msgTx.TxIn {
		valueIn := txIn.ValueIn
		if valueIn < 0 {
			str := fmt.Sprintf("treasury spend has negative value of %v",
				valueIn)
			return ruleError(ErrBadTxInput, str)
		}
		if valueIn > dcrutil.MaxAmount {
			str := fmt.Sprintf("treasury spend value of %v is higher than "+
				"max allowed value of %v", valueIn, dcrutil.MaxAmount)
			return ruleError(ErrBadTxInput, str)
		}
	}

	// A valid treasury spend must specify the entire amount that the treasury
	// is spending in the first input and commit to that amount in the script of
	// the first output.
	valueIn := msgTx.TxIn[0].ValueIn
	commitmentAmt := extractTreasurySpendCommitAmount(msgTx.TxOut[0].PkScript)
	if valueIn != commitmentAmt {
		str := fmt.Sprintf("treasury spend input value %v does not match "+
			"spend amount commitment %v", valueIn, commitmentAmt)
		return ruleError(ErrInvalidTSpendValueIn, str)
	}

	return nil
}

// sbssViolationHash returns the hash of the regular tree transaction at the
// given height whose output 0 was valid to be spent by a stake transaction in
// the same block under old consensus rules.  Returns nil when there isn't one.
func sbssViolationHash(params *chaincfg.Params, height int64) *chainhash.Hash {
	switch params.Net {
	case wire.MainNet:
		return sbssViolations[height]
	case wire.TestNet3:
		return sbssViolationsTestnet3[height]
	}
	return nil
}

// isSBSSViolation returns whether or not the utxo at the given height is one
// that was valid under old consensus rules but is no longer valid and would
// therefore be incorrectly rejected during initial sync.
func isSBSSViolation(params *chaincfg.Params, height int64, utxoHash *chainhash.Hash) bool {
	violationHash := sbssViolationHash(params, height)
	return violationHash != nil && *utxoHash == *violationHash
}

// CheckTransactionInputs performs a series of checks on the inputs to a
// transaction to ensure they are valid.  An example of some of the checks
// include verifying all inputs exist, ensuring the coinbase seasoning
// requirements are met, detecting double spends, validating all values and
// fees are in the legal range and the total output amount doesn't exceed the
// input amount, and verifying the signatures to prove the spender was the
// owner of the Decred and therefore allowed to spend them.  As it checks the
// inputs, it also calculates the total fees for the transaction and returns
// that value.
//
// NOTE: The transaction MUST have already been sanity checked with the
// [standalone.CheckTransactionSanity] function prior to calling this function.
func CheckTransactionInputs(subsidyCache *standalone.SubsidyCache,
	tx *dcrutil.Tx, txHeight int64, view *UtxoViewpoint, checkFraudProof bool,
	chainParams *chaincfg.Params, prevHeader *wire.BlockHeader,
	isTreasuryEnabled, isAutoRevocationsEnabled bool,
	subsidySplitVariant standalone.SubsidySplitVariant) (int64, error) {

	// NOTE: This check MUST come before the coinbase check because a
	// treasurybase will be identified as a coinbase as well.
	msgTx := tx.MsgTx()
	isTreasuryBase := isTreasuryEnabled && standalone.IsTreasuryBase(msgTx)

	// Coinbase transactions have no inputs.
	if !isTreasuryBase && standalone.IsCoinBaseTx(msgTx, isTreasuryEnabled) {
		return 0, nil
	}

	// -------------------------------------------------------------------
	// Decred stake transaction testing.
	// -------------------------------------------------------------------

	// Perform additional checks on ticket purchase transactions such as
	// ensuring the input type requirements are met and the output commitments
	// coincide with the inputs.
	isTicket := stake.IsSStx(msgTx)
	if isTicket {
		if err := checkTicketPurchaseInputs(msgTx, view); err != nil {
			return 0, err
		}
	}

	// Perform additional checks on vote transactions such as verifying that the
	// referenced ticket exists, the stakebase input commits to correct subsidy,
	// the output amounts adhere to the commitments of the referenced ticket,
	// and the ticket maturity requirements are met.
	//
	// Also keep track of whether or not it is a vote since some inputs need
	// to be skipped later.
	isVote := stake.IsSSGen(msgTx)
	if isVote {
		err := checkVoteInputs(subsidyCache, tx, txHeight, view, chainParams,
			prevHeader, isTreasuryEnabled, isAutoRevocationsEnabled,
			subsidySplitVariant)
		if err != nil {
			return 0, err
		}
	}

	// Perform additional checks on revocation transactions such as verifying
	// the referenced ticket exists, the output amounts adhere to the
	// commitments of the ticket, and the ticket maturity requirements are met.
	//
	// Also keep track of whether or not it is a revocation since some inputs
	// need to be skipped later.
	isRevocation := stake.IsSSRtx(msgTx)
	if isRevocation {
		err := checkRevocationInputs(tx, txHeight, view, chainParams,
			prevHeader, isTreasuryEnabled, isAutoRevocationsEnabled)
		if err != nil {
			return 0, err
		}
	}

	// The required maturity for revocation and vote outputs depends on whether
	// or not the treaury agenda is active.
	reqStakeOutMaturity := int64(chainParams.SStxChangeMaturity)
	if isTreasuryEnabled {
		reqStakeOutMaturity = int64(chainParams.CoinbaseMaturity)
	}

	// Perform additional checks on treasury spend transactions such as ensuring
	// they have a valid signature from a sanctioned key.
	//
	// Also keep track of whether or not it is a treasury spend for later.
	var isTreasurySpend bool
	if isTreasuryEnabled {
		signature, pubKey, err := stake.CheckTSpend(msgTx)
		isTreasurySpend = err == nil
		if isTreasurySpend {
			// The public key used to sign the treasury spend must be one of the
			// sanctioned pi keys.
			if !chainParams.PiKeyExists(pubKey) {
				str := fmt.Sprintf("unknown treasury spend pi key: %x", pubKey)
				return 0, ruleError(ErrUnknownPiKey, str)
			}

			// Verify that the signature is valid and corresponds to the
			// provided public key.
			err = verifyTSpendSignature(msgTx, signature, pubKey)
			if err != nil {
				str := fmt.Sprintf("failed to verify treasury spend signature:"+
					" %v", err)
				return 0, ruleError(ErrInvalidPiSignature, str)
			}
		}
	}

	// Perform additional checks on treasury spends such as verifying the input
	// values are sane and the spend amount commitment in the first output
	// matches the input amount.
	if isTreasurySpend {
		err := checkTreasurySpendInputs(tx.MsgTx())
		if err != nil {
			return 0, err
		}
	}

	// ---------------------------------------------------------
	// General transaction testing (and a few stake exceptions).
	// ---------------------------------------------------------

	// sumTotalAtomIn is a convenience func that adds the provided amount to the
	// total sum of all inputs while ensuring that the accumulator does not
	// overflow.  It also ensures the total does not exceed the max allowed per
	// transaction.
	//
	// In practice, at the time this comment is being written, it is not
	// possible to overflow the accumulator due to the combination of limits
	// placed on the amounts and number of inputs possible per transaction, but
	// be safe and check anyway in case that is no longer true at some point in
	// the future.
	var totalAtomIn int64
	sumTotalAtomIn := func(amount int64) error {
		var ok bool
		totalAtomIn, ok = addSigned(totalAtomIn, amount)
		if !ok {
			const str = "total value of all transaction inputs overflows " +
				"accumulator"
			return ruleError(ErrBadTxOutValue, str)
		}
		if totalAtomIn > dcrutil.MaxAmount {
			str := fmt.Sprintf("total value of all transaction inputs is %v "+
				"which is higher than max allowed value of %v", totalAtomIn,
				dcrutil.MaxAmount)
			return ruleError(ErrBadTxOutValue, str)
		}

		return nil
	}

	isTreasuryAdd := stake.IsTAdd(msgTx)
	isStakeTx := isTicket || isVote || isRevocation || isTreasuryAdd ||
		isTreasurySpend || isTreasuryBase

	txHash := tx.Hash()
	for idx, txIn := range msgTx.TxIn {
		// The stakebase of votes, treasurybases, and treasuryspends do not have
		// normal inputs, so handle them separately.
		//
		// Their input value commitments all contribute to the total input sum
		// and are safe to use here because they have been proven to commit to
		// correct values that are in a valid range previously.
		//
		// The input values correspond to the following:
		//   - Stakebases: the stake vote subsidy
		//   - Treasurybases: the treasury subsidy
		//   - Treasury spends: the amount to deduct from the treasury
		//
		// Treasurybases and treasury spends only have a single input, so their
		// index can only be 0.  That means their input sums could technically
		// just be set directly.  However, be paranoid and double check in case
		// that ever changes in the future.
		if idx == 0 && (isVote || isTreasuryBase || isTreasurySpend) {
			// The total of all input amounts must not be more than the max
			// allowed per transaction.  Also, ensure the accumulator does not
			// overflow.
			if err := sumTotalAtomIn(txIn.ValueIn); err != nil {
				return 0, err
			}
			continue
		}

		txInOutpoint := txIn.PreviousOutPoint
		txInHash := &txInOutpoint.Hash
		originTxIndex := txInOutpoint.Index
		utxoEntry := view.LookupEntry(txInOutpoint)
		if utxoEntry == nil || utxoEntry.IsSpent() {
			str := fmt.Sprintf("output %v referenced from transaction %s:%d "+
				"either does not exist or has already been spent", txInOutpoint,
				txHash, idx)
			return 0, ruleError(ErrMissingTxOut, str)
		}

		// Stake transactions are never allowed to spend transactions from the
		// regular or stake tree of the same block.
		if isStakeTx && utxoEntry.BlockHeight() == txHeight &&
			!isSBSSViolation(chainParams, txHeight, &txInOutpoint.Hash) {

			str := fmt.Sprintf("stake transaction input %s:%d tried to spend "+
				"output %v at same height %d", txHash, idx, txInOutpoint,
				txHeight)
			return 0, ruleError(ErrMissingTxOut, str)
		}

		// Check fraud proof witness data.

		// Using zero value outputs as inputs is banned.
		if utxoEntry.Amount() == 0 {
			str := fmt.Sprintf("tried to spend zero value output from input "+
				"%v:%v", txInHash, originTxIndex)
			return 0, ruleError(ErrZeroValueOutputSpend, str)
		}

		if checkFraudProof {
			if txIn.ValueIn != utxoEntry.Amount() {
				str := fmt.Sprintf("bad fraud check value in (expected %v, "+
					"given %v) for txIn %v", utxoEntry.Amount(), txIn.ValueIn,
					idx)
				return 0, ruleError(ErrFraudAmountIn, str)
			}

			if int64(txIn.BlockHeight) != utxoEntry.BlockHeight() {
				str := fmt.Sprintf("bad fraud check block height (expected %v, "+
					"given %v) for txIn %v", utxoEntry.BlockHeight(),
					txIn.BlockHeight, idx)
				return 0, ruleError(ErrFraudBlockHeight, str)
			}

			if txIn.BlockIndex != utxoEntry.BlockIndex() {
				str := fmt.Sprintf("bad fraud check block index (expected %v, "+
					"given %v) for txIn %v", utxoEntry.BlockIndex(),
					txIn.BlockIndex, idx)
				return 0, ruleError(ErrFraudBlockIndex, str)
			}
		}

		// Ensure the transaction is not spending coins which have not yet
		// reached the required coinbase maturity.
		coinbaseMaturity := int64(chainParams.CoinbaseMaturity)
		if utxoEntry.IsCoinBase() {
			originHeight := utxoEntry.BlockHeight()
			blocksSincePrev := txHeight - originHeight
			if blocksSincePrev < coinbaseMaturity {
				str := fmt.Sprintf("tried to spend coinbase transaction %v "+
					"from height %v at height %v before required maturity of "+
					"%v blocks", txInHash, originHeight, txHeight,
					coinbaseMaturity)
				return 0, ruleError(ErrImmatureSpend, str)
			}
		}

		// Ensure that the transaction is not spending coins from a transaction
		// that included an expiry but which has not yet reached coinbase
		// maturity many blocks.
		if utxoEntry.HasExpiry() {
			originHeight := utxoEntry.BlockHeight()
			blocksSincePrev := txHeight - originHeight
			if blocksSincePrev < coinbaseMaturity {
				str := fmt.Sprintf("tried to spend transaction %v including "+
					"an expiry from height %v at height %v before required "+
					"maturity of %v blocks", txInHash, originHeight, txHeight,
					coinbaseMaturity)
				return 0, ruleError(ErrExpiryTxSpentEarly, str)
			}
		}

		// OP_TGEN tagged outputs can only be spent after coinbase maturity many
		// blocks.
		scriptVer := utxoEntry.ScriptVersion()
		pkScript := utxoEntry.PkScript()
		if isTreasuryEnabled && stake.IsTreasuryGenScript(scriptVer, pkScript) {
			originHeight := utxoEntry.BlockHeight()
			blocksSincePrev := txHeight - originHeight
			if blocksSincePrev < coinbaseMaturity {
				str := fmt.Sprintf("tried to spend OP_TGEN output from tx %v "+
					"from height %v at height %v before required maturity of "+
					"%v blocks", txInHash, originHeight, txHeight,
					coinbaseMaturity)
				return 0, ruleError(ErrImmatureSpend, str)
			}
		}

		// The only transaction types that are allowed to spend from OP_SSTX
		// tagged outputs are votes and revocations.  So, check all the inputs
		// from non votes and revocations and make sure that they spend no
		// OP_SSTX tagged outputs.
		if !(isVote || isRevocation) {
			if stake.IsTicketPurchaseScript(scriptVer, pkScript) {
				str := fmt.Sprintf("tried to spend OP_SSTX output %v from a "+
					"transaction that is not a vote or revocation", txInOutpoint)
				return 0, ruleError(ErrTxSStxOutSpend, str)
			}
		}

		// Treasury adds are never spendable.
		if isTreasuryEnabled && scriptVer == 0 && len(pkScript) == 1 &&
			pkScript[0] == txscript.OP_TADD {

			str := fmt.Sprintf("tried to spend treasury add output %v",
				txInOutpoint)
			return 0, ruleError(ErrBadTxInput, str)
		}

		// OP_SSGEN and OP_SSRTX tagged outputs can only be spent after coinbase
		// maturity many blocks.
		if stake.IsRevocationScript(scriptVer, pkScript) ||
			stake.IsVoteScript(scriptVer, pkScript) {

			originHeight := utxoEntry.BlockHeight()
			blocksSincePrev := txHeight - originHeight
			if blocksSincePrev < reqStakeOutMaturity {
				str := fmt.Sprintf("tried to spend OP_SSGEN or OP_SSRTX "+
					"output %v from height %v at height %v before required "+
					"maturity of %v blocks", txInOutpoint, originHeight,
					txHeight, coinbaseMaturity)
				return 0, ruleError(ErrImmatureSpend, str)
			}
		}

		// Ticket change outputs may only be spent after ticket change maturity
		// many blocks.
		if stake.IsStakeChangeScript(scriptVer, pkScript) {
			originHeight := utxoEntry.BlockHeight()
			blocksSincePrev := txHeight - originHeight
			if blocksSincePrev < int64(chainParams.SStxChangeMaturity) {
				str := fmt.Sprintf("tried to spend ticket change output %v "+
					"from height %v at height %v before required maturity of "+
					"%v blocks", txInOutpoint, originHeight, txHeight,
					chainParams.SStxChangeMaturity)
				return 0, ruleError(ErrImmatureSpend, str)
			}
		}

		// Ensure the transaction amounts are in range.  Each of the output
		// values of the input transactions must not be negative or more than
		// the max allowed per transaction.  All amounts in a transaction are in
		// a unit value known as an atom.  One Decred is a quantity of atoms as
		// defined by the [dcrutil.AtomsPerCoin] constant.
		originTxAtom := utxoEntry.Amount()
		if originTxAtom < 0 {
			str := fmt.Sprintf("transaction output has negative value of %v",
				originTxAtom)
			return 0, ruleError(ErrBadTxOutValue, str)
		}
		if originTxAtom > dcrutil.MaxAmount {
			str := fmt.Sprintf("transaction output value of %v is higher than "+
				"max allowed value of %v", originTxAtom, dcrutil.MaxAmount)
			return 0, ruleError(ErrBadTxOutValue, str)
		}

		// The total of all input amounts must not be more than the max allowed
		// per transaction.  Also, ensure the accumulator does not overflow.
		if err := sumTotalAtomIn(originTxAtom); err != nil {
			return 0, err
		}
	}

	// Calculate the total output amount for this transaction.  It is safe to
	// ignore overflow and out of range errors here because those error
	// conditions would have already been caught by the transaction sanity
	// checks.
	var totalAtomOut int64
	for _, txOut := range tx.MsgTx().TxOut {
		totalAtomOut += txOut.Value
	}

	// Ensure the transaction does not spend more than its inputs.
	if totalAtomIn < totalAtomOut {
		str := fmt.Sprintf("total value of all transaction inputs for "+
			"transaction %v is %v which is less than the amount spent of %v",
			txHash, totalAtomIn, totalAtomOut)
		return 0, ruleError(ErrSpendTooHigh, str)
	}

	txFeeInAtom := totalAtomIn - totalAtomOut
	return txFeeInAtom, nil
}

// countSigOps returns the number of signature operations for all input and
// output scripts in the provided transaction.  This uses the quicker, but
// imprecise, signature operation counting mechanism from the script engine.
func countSigOps(tx *dcrutil.Tx, isCoinBase bool, isVote bool, isTreasuryEnabled bool) (uint32, error) {
	// Treasurybases do not have any signature operations.
	msgTx := tx.MsgTx()
	if isTreasuryEnabled && stake.IsTreasuryBase(msgTx) {
		return 0, nil
	}

	// Determine which transaction inputs to consider.  Coinbase transactions
	// and the first input (aka stakebase) of a vote do not have normal input
	// scripts to consider.
	var txInStartIdx int
	txIns := msgTx.TxIn
	if isCoinBase {
		txIns = nil
	} else if isVote && len(txIns) > 0 {
		txInStartIdx = 1
		txIns = txIns[txInStartIdx:]
	}

	// Accumulate the number of signature operations in all relevant transaction
	// inputs.
	var totalSigOps uint32
	var ok bool
	for txInIdx, txIn := range txIns {
		sigScript := txIn.SignatureScript
		numSigOps := txscript.GetSigOpCount(sigScript, isTreasuryEnabled)
		totalSigOps, ok = addUnsigned(totalSigOps, uint32(numSigOps))
		if !ok {
			str := fmt.Sprintf("input %v:%d signature script causes signature "+
				"operation count to overflow", tx.Hash(), txInIdx+txInStartIdx)
			return 0, ruleError(ErrTooManySigOps, str)
		}
	}

	// Accumulate the number of signature operations in all transaction outputs.
	for txOutIdx, txOut := range msgTx.TxOut {
		numSigOps := txscript.GetSigOpCount(txOut.PkScript, isTreasuryEnabled)
		totalSigOps, ok = addUnsigned(totalSigOps, uint32(numSigOps))
		if !ok {
			str := fmt.Sprintf("output %v:%d public key script causes "+
				"signature operation count to overflow", tx.Hash(), txOutIdx)
			return 0, ruleError(ErrTooManySigOps, str)
		}
	}

	return totalSigOps, nil
}

// countP2SHSigOps returns the number of signature operations for all input
// transactions which are of the pay-to-script-hash type.  This uses the
// precise, signature operation counting mechanism from the script engine which
// requires access to the input transaction scripts.
func countP2SHSigOps(tx *dcrutil.Tx, isCoinBase bool, isVote bool, view *UtxoViewpoint, isTreasuryEnabled bool) (uint32, error) {
	// Coinbase transactions have no interesting inputs.
	if isCoinBase {
		return 0, nil
	}

	// Treasury spend and treasurybase transactions have no P2SH inputs, but
	// they are only recognized as the associated transactions once the
	// treasury agenda is active.
	msgTx := tx.MsgTx()
	if isTreasuryEnabled {
		if stake.IsTSpend(msgTx) || stake.IsTreasuryBase(msgTx) {
			return 0, nil
		}
	}

	// The first input (aka stakebase) of votes have no P2SH inputs.
	var txInStartIdx int
	txIns := msgTx.TxIn
	if isVote && len(txIns) > 0 {
		txInStartIdx = 1
		txIns = txIns[txInStartIdx:]
	}

	// Accumulate the number of signature operations from all pay-to-script-hash
	// transaction inputs.
	var totalSigOps uint32
	for txInIndex, txIn := range txIns {
		// Ensure the referenced input transaction is available.
		txInOutpoint := txIn.PreviousOutPoint
		utxoEntry := view.LookupEntry(txInOutpoint)
		if utxoEntry == nil || utxoEntry.IsSpent() {
			str := fmt.Sprintf("output %v referenced from transaction %s:%d "+
				"either does not exist or has already been spent", txInOutpoint,
				tx.Hash(), txInIndex+txInStartIdx)
			return 0, ruleError(ErrMissingTxOut, str)
		}

		// Skip inputs that aren't pay-to-script-hash.
		pkScript := utxoEntry.PkScript()
		if !txscript.IsPayToScriptHash(pkScript) {
			continue
		}

		// Count the precise number of signature operations in the referenced
		// public key script.
		var ok bool
		sigScript := txIn.SignatureScript
		numSigOps := txscript.GetPreciseSigOpCount(sigScript, pkScript,
			isTreasuryEnabled)
		totalSigOps, ok = addUnsigned(totalSigOps, uint32(numSigOps))
		if !ok {
			str := fmt.Sprintf("output %v public key script causes signature "+
				"operations count to overflow", txInOutpoint)
			return 0, ruleError(ErrTooManySigOps, str)
		}
	}

	return totalSigOps, nil
}

// CountTotalSigOps returns the total number of signature operations for the
// given transaction.  This includes all input and output scripts as well as
// signature operations in any redeemed pay-to-script-hash inputs.
func CountTotalSigOps(tx *dcrutil.Tx, isCoinBase, isVote bool, view *UtxoViewpoint, isTreasuryEnabled bool) (uint32, error) {
	// Count the number of regular signature operations.
	numSigOps, err := countSigOps(tx, isCoinBase, isVote, isTreasuryEnabled)
	if err != nil {
		return 0, err
	}

	// Count the number of precise pay-to-script-hash signature operations.
	numP2SHSigOps, err := countP2SHSigOps(tx, isCoinBase, isVote, view,
		isTreasuryEnabled)
	if err != nil {
		return 0, err
	}

	// Ensure the combined total does not overflow.
	totalSigOps, ok := addUnsigned(numSigOps, numP2SHSigOps)
	if !ok {
		str := fmt.Sprintf("tx %v total signature operations overflow",
			tx.Hash())
		return 0, ruleError(ErrTooManySigOps, str)
	}

	return totalSigOps, nil
}

// checkStakeBaseAmounts calculates the total amount given as subsidy from
// single stakebase transactions (votes) within a block.  This function skips a
// ton of checks already performed by CheckTransactionInputs.
func checkStakeBaseAmounts(subsidyCache *standalone.SubsidyCache, height int64,
	txs []*dcrutil.Tx, view *UtxoViewpoint,
	subsidySplitVariant standalone.SubsidySplitVariant) error {

	for _, tx := range txs {
		msgTx := tx.MsgTx()
		if stake.IsSSGen(msgTx) {
			// Ensure the input is available.
			txInOutpoint := msgTx.TxIn[1].PreviousOutPoint
			txInHash := &txInOutpoint.Hash
			utxoEntry, exists := view.entries[txInOutpoint]
			if !exists || utxoEntry == nil {
				str := fmt.Sprintf("couldn't find input tx %v "+
					"for stakebase amounts check", txInHash)
				return ruleError(ErrTicketUnavailable, str)
			}

			originTxAtom := utxoEntry.Amount()

			totalOutputs := int64(0)
			// Sum up the outputs.
			for _, out := range msgTx.TxOut {
				totalOutputs += out.Value
			}

			difference := totalOutputs - originTxAtom

			// Subsidy aligns with the height being voting on, not with the
			// height of the current block.
			calcSubsidy := subsidyCache.CalcStakeVoteSubsidyV3(height-1,
				subsidySplitVariant)

			if difference > calcSubsidy {
				str := fmt.Sprintf("ssgen tx %v spent more "+
					"than allowed (spent %v, allowed %v)",
					tx.Hash(), difference, calcSubsidy)
				return ruleError(ErrSSGenSubsidy, str)
			}
		}
	}

	return nil
}

// getStakeBaseAmounts calculates the total amount given as subsidy from the
// collective stakebase transactions (votes) within a block.  This function
// skips a ton of checks already performed by CheckTransactionInputs.
func getStakeBaseAmounts(txs []*dcrutil.Tx, view *UtxoViewpoint) (int64, error) {
	totalInputs := int64(0)
	totalOutputs := int64(0)
	for _, tx := range txs {
		msgTx := tx.MsgTx()
		if stake.IsSSGen(msgTx) {
			// Ensure the input is available.
			txInOutpoint := msgTx.TxIn[1].PreviousOutPoint
			txInHash := &txInOutpoint.Hash
			utxoEntry, exists := view.entries[txInOutpoint]
			if !exists || utxoEntry == nil {
				str := fmt.Sprintf("couldn't find input tx %v "+
					"for stakebase amounts get", txInHash)
				return 0, ruleError(ErrTicketUnavailable, str)
			}

			originTxAtom := utxoEntry.Amount()

			totalInputs += originTxAtom

			// Sum up the outputs.
			for _, out := range msgTx.TxOut {
				totalOutputs += out.Value
			}
		}
	}

	return totalOutputs - totalInputs, nil
}

// checkTransactionsAndConnect is the local function used to check the
// transaction inputs for a transaction list given a predetermined utxo view.
// After ensuring the transaction is valid, the transaction is connected to the
// utxo view.
//
// It returns the total fees paid by the transactions or 0 when the error is not
// nil.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) checkTransactionsAndConnect(inputFees dcrutil.Amount,
	node *blockNode, txs []*dcrutil.Tx, view *UtxoViewpoint,
	stxos *[]spentTxOut, stakeTree bool,
	subsidySplitVariant standalone.SubsidySplitVariant) (dcrutil.Amount, error) {

	isTreasuryEnabled, err := b.isTreasuryAgendaActive(node.parent)
	if err != nil {
		return 0, err
	}

	// Determine if the automatic ticket revocations agenda is active as of the
	// block being checked.
	isAutoRevocationsEnabled, err := b.isAutoRevocationsAgendaActive(node.parent)
	if err != nil {
		return 0, err
	}

	// Perform several checks on the inputs for each transaction.  Also
	// accumulate the total fees.  This could technically be combined with
	// the loop above instead of running another loop over the
	// transactions, but by separating it we can avoid running the more
	// expensive (though still relatively cheap as compared to running the
	// scripts) checks against all the inputs when the signature operations
	// are out of bounds.
	totalFees := int64(inputFees) // Stake tx tree carry forward
	prevHeader := node.parent.Header()
	var cumulativeSigOps uint32
	for idx, tx := range txs {
		// Since the first (and only the first) transaction has already been
		// verified to be a coinbase transaction, use (idx == 0) && !stakeTree
		// as an optimization rather than having to do a full coinbase check
		// again.
		isCoinBase := (idx == 0) && !stakeTree
		isVote := stakeTree && stake.IsSSGen(tx.MsgTx())

		// The number of signature operations must not overflow the accumulator
		// and be less than the maximum allowed per block.
		var ok bool
		numSigOps, err := CountTotalSigOps(tx, isCoinBase, isVote, view,
			isTreasuryEnabled)
		if err != nil {
			return 0, err
		}
		cumulativeSigOps, ok = addUnsigned(cumulativeSigOps, numSigOps)
		if !ok {
			str := fmt.Sprintf("tx %v causes block signature operation count "+
				"to overflow", tx.Hash())
			return 0, ruleError(ErrTooManySigOps, str)
		}
		if cumulativeSigOps > MaxSigOpsPerBlock {
			str := fmt.Sprintf("block contains too many signature operations "+
				"- got %v, max %v", cumulativeSigOps, MaxSigOpsPerBlock)
			return 0, ruleError(ErrTooManySigOps, str)
		}

		// Perform a series of checks on the inputs to the transaction to ensure
		// they are valid and calculate the total fees for it.
		//
		// An example of some of the checks include verifying all inputs exist,
		// ensuring the coinbase seasoning requirements are met, detecting
		// double spends, validating all values and fees are in the legal range,
		// the total output amount doesn't exceed the input amount, and
		// verifying the signatures to prove the spender was the owner of the
		// coins and therefore allowed to spend them.
		const checkFraudProof = true
		txFee, err := CheckTransactionInputs(b.subsidyCache, tx, node.height,
			view, checkFraudProof, b.chainParams, &prevHeader,
			isTreasuryEnabled, isAutoRevocationsEnabled, subsidySplitVariant)
		if err != nil {
			log.Tracef("CheckTransactionInputs failed; error returned: %v", err)
			return 0, err
		}

		// Sum the total fees and ensure they do overflow the accumulator.
		totalFees, ok = addSigned(totalFees, txFee)
		if !ok {
			const str = "total fees for block overflows accumulator"
			return 0, ruleError(ErrBadFees, str)
		}

		// Update the view to mark all utxos spent by the transaction as spent
		// and add all of the outputs for this transaction which are not
		// provably unspendable as available utxos.
		//
		// Also, update the passed spent txos slice to contain an entry for each
		// output the transaction spends.
		if !stakeTree {
			view.connectRegularTransaction(tx, node.height, uint32(idx),
				stxos, isTreasuryEnabled)
		} else {
			view.connectStakeTransaction(tx, node.height, uint32(idx),
				stxos, isTreasuryEnabled)
		}
	}
	if !stakeTree {
		view.zeroConfOuts = nil
	}

	// The total output values of the coinbase transaction must not exceed
	// the expected subsidy value plus total transaction fees gained from
	// mining the block.  It is safe to ignore overflow and out of range
	// errors here because those error conditions would have already been
	// caught by the transaction sanity checks.
	if !stakeTree { // TxTreeRegular
		// Apply penalty to fees if we're at stake validation height.
		if node.height >= b.chainParams.StakeValidationHeight {
			totalFees *= int64(node.voters)
			totalFees /= int64(b.chainParams.TicketsPerBlock)
		}

		var totalAtomOutRegular int64

		for _, txOut := range txs[0].MsgTx().TxOut {
			totalAtomOutRegular += txOut.Value
		}

		var expAtomOut int64
		if node.height == 1 {
			expAtomOut = b.subsidyCache.CalcBlockSubsidy(node.height)
		} else {
			subsidyWork := b.subsidyCache.CalcWorkSubsidyV3(node.height,
				node.voters, subsidySplitVariant)
			subsidyTreasury := b.subsidyCache.CalcTreasurySubsidy(node.height,
				node.voters, isTreasuryEnabled)
			if isTreasuryEnabled {
				// The treasury payout is done via a treasurybase in the stake
				// tree when the treasury agenda is active.
				expAtomOut = subsidyWork + totalFees
			} else {
				expAtomOut = subsidyWork + subsidyTreasury + totalFees
			}
		}

		// AmountIn for the input should be equal to the subsidy.
		coinbaseIn := txs[0].MsgTx().TxIn[0]
		subsidyWithoutFees := expAtomOut - totalFees
		if (coinbaseIn.ValueIn != subsidyWithoutFees) &&
			(node.height > 0) {
			errStr := fmt.Sprintf("bad coinbase subsidy in input;"+
				" got %v, expected %v", coinbaseIn.ValueIn,
				subsidyWithoutFees)
			return 0, ruleError(ErrBadCoinbaseAmountIn, errStr)
		}

		if totalAtomOutRegular > expAtomOut {
			str := fmt.Sprintf("coinbase transaction for block %v"+
				" pays %v which is more than expected value "+
				"of %v", node.hash, totalAtomOutRegular,
				expAtomOut)
			return 0, ruleError(ErrBadCoinbaseValue, str)
		}
	} else { // TxTreeStake
		// When treasury is enabled check treasurybase value
		if node.height > 1 && isTreasuryEnabled {
			if len(txs) == 0 {
				// This should be impossible to hit but we
				// mimic the other len tests in this block.
				str := fmt.Sprintf("empty tx tree stake, "+
					"expected treasurybase at height %v",
					node.height)
				return 0, ruleError(ErrNoStakeTx, str)
			}
			subsidyTax := b.subsidyCache.CalcTreasurySubsidy(node.height,
				node.voters, isTreasuryEnabled)
			treasurybaseIn := txs[0].MsgTx().TxIn[0]
			if treasurybaseIn.ValueIn != subsidyTax {
				errStr := fmt.Sprintf("bad treasurybase "+
					"subsidy in input; got %v, expected %v",
					treasurybaseIn.ValueIn,
					subsidyTax)
				return 0, ruleError(ErrBadTreasurybaseAmountIn, errStr)
			}
		}

		if len(txs) == 0 &&
			node.height < b.chainParams.StakeValidationHeight {
			return dcrutil.Amount(totalFees), nil
		}
		if len(txs) == 0 &&
			node.height >= b.chainParams.StakeValidationHeight {
			str := fmt.Sprintf("empty tx tree stake in block " +
				"after stake validation height")
			return 0, ruleError(ErrNoStakeTx, str)
		}

		err := checkStakeBaseAmounts(b.subsidyCache, node.height, txs, view,
			subsidySplitVariant)
		if err != nil {
			return 0, err
		}

		totalAtomOutStake, err := getStakeBaseAmounts(txs, view)
		if err != nil {
			return 0, err
		}

		var expAtomOut int64
		if node.height >= b.chainParams.StakeValidationHeight {
			// Subsidy aligns with the height being voting on, not with the
			// height of the current block.
			voteSubsidy := b.subsidyCache.CalcStakeVoteSubsidyV3(node.height-1,
				subsidySplitVariant)
			expAtomOut = voteSubsidy * int64(node.voters)
		}

		if totalAtomOutStake > expAtomOut {
			str := fmt.Sprintf("stakebase transactions for block pays %v "+
				"which is more than expected value of %v", totalAtomOutStake,
				expAtomOut)
			return 0, ruleError(ErrBadStakebaseValue, str)
		}
	}

	return dcrutil.Amount(totalFees), nil
}

// consensusScriptVerifyFlags returns the script flags that must be used when
// executing transaction scripts to enforce the consensus rules. This includes
// any flags required as the result of any agendas that have passed and become
// active.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) consensusScriptVerifyFlags(node *blockNode) (txscript.ScriptFlags, error) {
	scriptFlags := txscript.ScriptVerifyCleanStack |
		txscript.ScriptVerifyCheckLockTimeVerify

	// Enable enforcement of OP_CSV and OP_SHA256 if the stake vote
	// for the agenda is active.
	lnFeaturesActive, err := b.isLNFeaturesAgendaActive(node.parent)
	if err != nil {
		return 0, err
	}
	if lnFeaturesActive {
		scriptFlags |= txscript.ScriptVerifyCheckSequenceVerify
		scriptFlags |= txscript.ScriptVerifySHA256
	}

	// Enable OP_TADD/OP_TSPEND/OP_TGEN if treasury opcodes are active.
	isTreasuryEnabled, err := b.isTreasuryAgendaActive(node.parent)
	if err != nil {
		return 0, err
	}
	if isTreasuryEnabled {
		scriptFlags |= txscript.ScriptVerifyTreasury
	}

	return scriptFlags, err
}

// tspendChecks verifies that a TSpend is allowed to be mined in the provided
// block. It verifies that it is on a TVI, is within the correct window, has
// not been mined before and that it doesn't overspend the treasury. This
// function assumes that the treasury agenda is enabled.
//
// The caller MUST have already called [checkTreasurySpendInputs] on all
// treasury spends in the block and prior to calling this method.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) tspendChecks(prevNode *blockNode, block *dcrutil.Block) error {
	blockHeight := prevNode.height + 1
	isTVI := standalone.IsTreasuryVoteInterval(uint64(blockHeight),
		b.chainParams.TreasuryVoteInterval)

	// NOTE: Treasury spend transactions are rejected from blocks that are not
	// on a treasury vote interval during the contextual block checks.  Thus,
	// there are no additional checks in that case.
	if !isTVI {
		return nil
	}

	var totalTSpendAmount int64
	for _, stx := range block.STransactions() {
		if !stake.IsTSpend(stx.MsgTx()) {
			continue
		}

		// Assert that the treasury spend is inside the correct window.
		exp := stx.MsgTx().Expiry
		if !standalone.InsideTSpendWindow(blockHeight,
			exp, b.chainParams.TreasuryVoteInterval,
			b.chainParams.TreasuryVoteIntervalMultiplier) {

			str := fmt.Sprintf("block at height %d contains treasury spend "+
				"transaction %v with expiry %v that is outside of the valid "+
				"window", blockHeight, stx.Hash(), exp)
			return ruleError(ErrInvalidTSpendWindow, str)
		}

		// A valid treasury spend always stores the entire amount that the
		// treasury is spending in the first input.  It is safe to use since it
		// has already been verified to match the commitment value.
		//
		// The extra overflow checks could technically be avoided here because
		// the treasury spends are a subset of all transactions in the tree
		// which means the overall sum for all transactions would overflow and
		// cause the block to be rejected anyway, but be paranoid to protect
		// against refactors violating that assumption.
		var ok bool
		valueIn := stx.MsgTx().TxIn[0].ValueIn
		totalTSpendAmount, ok = addSigned(totalTSpendAmount, valueIn)
		if !ok {
			const str = "total value of all treasury spends overflows accumulator"
			return ruleError(ErrBadTxOutValue, str)
		}

		// Verify this TSpend hash has not been included in a
		// prior block.
		err := b.checkTSpendExists(prevNode, *stx.Hash())
		if err != nil {
			str := fmt.Sprintf("block contains a TSpend "+
				"transaction (%v) that has been mined "+
				"in another block: %v", stx.Hash(), err)
			return ruleError(ErrTSpendExists, str)
		}

		// Verify that this TSpend has enough votes to be
		// included on the blockchain.
		err = b.checkTSpendHasVotes(prevNode, stx)
		if err != nil {
			str := fmt.Sprintf("block contains a TSpend "+
				"transaction (%v) that does not have "+
				"enough votes: %v", stx.Hash(), err)
			return ruleError(ErrNotEnoughTSpendVotes, str)
		}
	}

	// Check the aggregate of all TSpend transactions is within bounds of
	// the treasury account. This function is only called when we are on a
	// TVI and if we have accumulated expenditures.
	if isTVI && totalTSpendAmount > 0 {
		// Verify TSpend expenditure is within range.
		err := b.checkTSpendsExpenditure(prevNode, totalTSpendAmount)
		if err != nil {
			str := fmt.Sprintf("block contains a TSpend that "+
				"has an invalid expenditure: %v", err)
			return ruleError(ErrInvalidExpenditure, str)
		}
	}

	return nil
}

// checkConnectBlock performs several checks to confirm connecting the passed
// block to the chain represented by the passed view does not violate any
// rules.  In addition, the passed view is updated to spend all of the
// referenced outputs and add all of the new utxos created by block.  Thus, the
// view will represent the state of the chain as if the block were actually
// connected and consequently the best hash for the view is also updated to
// passed block.
//
// When the header commitments parameter is not nil, it will be updated with the
// commitment data created by the function in order to perform validation so
// the caller is able to reuse it without having to recreate it.  The caller may
// specify nil if the data is not desired.
//
// An example of some of the checks performed are ensuring connecting the block
// would not cause any duplicate transaction hashes for old transactions that
// aren't already fully spent, double spends, exceeding the maximum allowed
// signature operations per block, invalid values in relation to the expected
// block subsidy, or fail transaction script validation.
//
// The CheckConnectBlockTemplate function makes use of this function to perform
// the bulk of its work.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) checkConnectBlock(node *blockNode, block, parent *dcrutil.Block, view *UtxoViewpoint, stxos *[]spentTxOut, hdrCommitments *headerCommitmentData) error {
	// Ensure the view is for the node being checked.
	parentHash := &block.MsgBlock().Header.PrevBlock
	if !view.BestHash().IsEqual(parentHash) {
		return AssertError(fmt.Sprintf("inconsistent view when "+
			"checking block connection: best hash is %v instead "+
			"of expected %v", view.BestHash(), parentHash))
	}

	// Check that either the coinbase or the treasurybase pays the treasury the
	// correct amount depending on the result of the treasury agenda vote that
	// modifies the semantics of the payout.
	isTreasuryEnabled, err := b.isTreasuryAgendaActive(node.parent)
	if err != nil {
		return err
	}
	if isTreasuryEnabled {
		err := checkTreasuryBase(b.subsidyCache, block.STransactions()[0],
			node.height, node.voters)
		if err != nil {
			return err
		}
	} else {
		err := coinbasePaysTreasuryAddress(b.subsidyCache,
			block.Transactions()[0], node.height, node.voters, b.chainParams)
		if err != nil {
			return err
		}
	}

	// Don't run scripts if this node is both an ancestor of the assumed valid
	// block and an ancestor of the best header since the validity is verified
	// via the assumed valid node (all transactions are included in the merkle
	// root hash and any changes will therefore be detected by the assumed valid
	// node).  This is a huge optimization because running the scripts is the
	// most time consuming portion of block handling.
	runScripts := !b.bulkImportMode && !b.isAssumeValidAncestor(node)
	var scriptFlags txscript.ScriptFlags
	if runScripts {
		var err error
		scriptFlags, err = b.consensusScriptVerifyFlags(node)
		if err != nil {
			return err
		}
	}

	// Determine if the automatic ticket revocations agenda is active as of the
	// block being checked.
	isAutoRevocationsEnabled, err := b.isAutoRevocationsAgendaActive(node.parent)
	if err != nil {
		return err
	}

	// Disconnect all of the transactions in the regular transaction tree of
	// the parent if the block being checked votes against it.
	if node.height > 1 && !voteBitsApproveParent(node.voteBits) {
		isParentTrsyEnabled, err := b.isTreasuryAgendaActive(grandparent(node))
		if err != nil {
			return err
		}

		err = view.disconnectDisapprovedBlock(b.db, parent, isParentTrsyEnabled)
		if err != nil {
			return err
		}
	}

	// Ensure the stake transaction tree does not contain any transactions
	// that 'overwrite' older transactions which are not fully spent.
	err = b.checkDupTxs(block.STransactions(), view, wire.TxTreeStake)
	if err != nil {
		log.Tracef("checkDupTxs failed for stake tree: %v", err)
		return err
	}

	// Add utxo entries that were valid under old consensus rules but are no
	// longer valid and would therefore cause the block to be incorrectly
	// rejected.
	view.addSBSSViolations(b.chainParams, block, isTreasuryEnabled)

	// Load all of the utxos referenced by the inputs for all transactions in
	// the block that are not already in the utxo view from the backing store.
	//
	// These utxo entries are needed for verification of things such as
	// transaction inputs, counting pay-to-script-hashes, and scripts.
	err = view.fetchInputUtxos(block, isTreasuryEnabled)
	if err != nil {
		return err
	}

	// Determine which subsidy split variant to use depending on the agendas
	// that are active as of the block being checked.
	isSubsidySplitEnabled, err := b.isSubsidySplitAgendaActive(node.parent)
	if err != nil {
		return err
	}
	isSubsidySplitR2Enabled, err := b.isSubsidySplitR2AgendaActive(node.parent)
	if err != nil {
		return err
	}
	subsidySplitVariant := standalone.SSVOriginal
	switch {
	case isSubsidySplitR2Enabled:
		subsidySplitVariant = standalone.SSVDCP0012
	case isSubsidySplitEnabled:
		subsidySplitVariant = standalone.SSVDCP0010
	}

	const stakeTreeTrue = true
	stakeTreeFees, err := b.checkTransactionsAndConnect(0, node,
		block.STransactions(), view, stxos, stakeTreeTrue, subsidySplitVariant)
	if err != nil {
		log.Tracef("checkTransactionsAndConnect failed for stake tree: %v", err)
		return err
	}

	// Verify treasury spends.  This is done relatively late because the
	// database needs to be coherent and it depends on input checks already
	// being done.
	if isTreasuryEnabled {
		err = b.tspendChecks(node.parent, block)
		if err != nil {
			return err
		}
	}

	// Enforce all relative lock times via sequence numbers for the stake
	// transaction tree once the stake vote for the agenda is active.
	var prevMedianTime time.Time
	lnFeaturesActive, err := b.isLNFeaturesAgendaActive(node.parent)
	if err != nil {
		return err
	}
	if lnFeaturesActive {
		// Use the past median time of the *previous* block in order
		// to determine if the transactions in the current block are
		// final.
		prevMedianTime = node.parent.CalcPastMedianTime()

		for _, stx := range block.STransactions() {
			sequenceLock, err := b.calcSequenceLock(node, stx,
				view, true)
			if err != nil {
				return err
			}
			if !SequenceLockActive(sequenceLock, node.height,
				prevMedianTime) {

				str := fmt.Sprintf("block contains " +
					"stake transaction whose input " +
					"sequence locks are not met")
				return ruleError(ErrUnfinalizedTx, str)
			}
		}
	}

	if runScripts {
		err = checkBlockScripts(block, view, false, scriptFlags,
			b.sigCache, isAutoRevocationsEnabled)
		if err != nil {
			log.Tracef("checkBlockScripts failed; error returned "+
				"on txtreestake of cur block: %v", err)
			return err
		}
	}

	// Ensure the regular transaction tree does not contain any transactions
	// that 'overwrite' older transactions which are not fully spent.
	err = b.checkDupTxs(block.Transactions(), view, wire.TxTreeRegular)
	if err != nil {
		log.Tracef("checkDupTxs failed for regular tree: %v", err)
		return err
	}

	const stakeTreeFalse = false
	_, err = b.checkTransactionsAndConnect(stakeTreeFees, node,
		block.Transactions(), view, stxos, stakeTreeFalse, subsidySplitVariant)
	if err != nil {
		log.Tracef("checkTransactionsAndConnect failed for regular tree: %v",
			err)
		return err
	}

	// Enforce all relative lock times via sequence numbers for the regular
	// transaction tree once the stake vote for the agenda is active.
	if lnFeaturesActive {
		// Skip the coinbase since it does not have any inputs and thus
		// lock times do not apply.
		for _, tx := range block.Transactions()[1:] {
			sequenceLock, err := b.calcSequenceLock(node, tx, view, true)
			if err != nil {
				return err
			}
			if !SequenceLockActive(sequenceLock, node.height,
				prevMedianTime) {

				str := fmt.Sprintf("block contains " +
					"transaction whose input sequence " +
					"locks are not met")
				return ruleError(ErrUnfinalizedTx, str)
			}
		}
	}

	// Create a version 2 GCS filter for the block and set the filter into the
	// caller provided header commitment data when requested.
	//
	// This approach is used because the filter creation requires the state of
	// the utxo set after all transactions in the block have been added to it
	// since some of the referenced scripts might be outputs of transactions
	// earlier in the block which will typically not already be available in the
	// view for the caller until after this function returns.  That means the
	// caller would have to perform duplicate work that this function already
	// performs to be able to create the filter.  Since the filter is needed at
	// this point to verify the header commitments, a good option is to simply
	// create it here and allow the caller to request the filter be returned to
	// it.
	filter, err := blockcf2.Regular(block.MsgBlock(), view)
	if err != nil {
		return ruleError(ErrMissingTxOut, err.Error())
	}
	filterHash := filter.Hash()
	if hdrCommitments != nil {
		hdrCommitments.filter = filter
		hdrCommitments.filterHash = filterHash
	}

	// The calculated commitment root must match the associated entry in the
	// header once the vote for the header commitments agenda is active.
	//
	// The header commitments agenda combines the existing stake tree merkle
	// root header field with the regular merkle root field and repurposes the
	// stake root field to house the commitment root instead.
	hdrCommitmentsActive, err := b.isHeaderCommitmentsAgendaActive(node.parent)
	if err != nil {
		return err
	}
	if hdrCommitmentsActive {
		wantCommitmentRoot := CalcCommitmentRootV1(filterHash)
		header := &block.MsgBlock().Header
		if header.StakeRoot != wantCommitmentRoot {
			str := fmt.Sprintf("block commitment root is invalid - block "+
				"header indicates %v, but calculated value is %v",
				header.StakeRoot, wantCommitmentRoot)
			return ruleError(ErrBadCommitmentRoot, str)
		}
	}

	if runScripts {
		err = checkBlockScripts(block, view, true, scriptFlags,
			b.sigCache, isAutoRevocationsEnabled)
		if err != nil {
			log.Tracef("checkBlockScripts failed for regular tree: %v", err)
			return err
		}
	}

	// First block has special rules concerning the ledger.
	if node.height == 1 {
		err := blockOneCoinbasePaysTokens(block.Transactions()[0],
			b.chainParams)
		if err != nil {
			return err
		}
	}

	// Update the best hash for view to include this block since all of its
	// transactions have been connected.
	view.SetBestHash(&node.hash)

	return nil
}

// CheckConnectBlockTemplate fully validates that connecting the passed block to
// either the tip of the main chain or its parent does not violate any consensus
// rules, aside from the proof of work requirement.  The block must connect to
// the current tip of the main chain or its parent.
//
// This function is safe for concurrent access.
func (b *BlockChain) CheckConnectBlockTemplate(block *dcrutil.Block) error {
	b.chainLock.Lock()
	defer b.chainLock.Unlock()

	// Skip the proof of work check as this is just a block template.
	flags := BFNoPoWCheck

	// The block template must build off the current tip of the main chain
	// or its parent.
	tip := b.bestChain.Tip()
	var prevNode *blockNode
	parentHash := block.MsgBlock().Header.PrevBlock
	if parentHash == tip.hash {
		prevNode = tip
	} else if tip.parent != nil && parentHash == tip.parent.hash {
		prevNode = tip.parent
	}
	if prevNode == nil {
		var str string
		if tip.parent != nil {
			str = fmt.Sprintf("previous block must be the current chain tip "+
				"%s or its parent %s, but got %s", tip.hash, tip.parent.hash,
				parentHash)
		} else {
			str = fmt.Sprintf("previous block must be the current chain tip "+
				"%s, but got %s", tip.hash, parentHash)
		}
		return ruleError(ErrInvalidTemplateParent, str)
	}

	// The block must pass all preconditions that are required before any
	// further validation of the block data.
	if _, err := b.checkBlockDataPreconditions(block, prevNode); err != nil {
		return err
	}

	// Perform context-free sanity checks on the block and its transactions.
	err := checkBlockSanity(block, b.timeSource, flags, b.chainParams)
	if err != nil {
		return err
	}

	// The block must pass all of the validation rules which depend on having
	// the headers of all ancestors available, but do not rely on having the
	// full block data of all ancestors available.
	err = b.checkBlockPositional(block, prevNode, flags)
	if err != nil {
		return err
	}

	// The block must pass all of the validation rules which depend on having
	// the full block data for all of its ancestors available.
	err = b.checkBlockContext(block, prevNode, flags)
	if err != nil {
		return err
	}

	newNode := newBlockNode(&block.MsgBlock().Header, prevNode)
	newNode.populateTicketInfo(stake.FindSpentTicketsInBlock(block.MsgBlock()))

	// Use the chain state as is when extending the main (best) chain.
	if prevNode.hash == tip.hash {
		// Grab the parent block since it is required throughout the block
		// connection process.
		parent, err := b.fetchMainChainBlockByNode(prevNode)
		if err != nil {
			return ruleError(ErrMissingParent, err.Error())
		}

		view := NewUtxoViewpoint(b.utxoCache)
		view.SetBestHash(&tip.hash)

		return b.checkConnectBlock(newNode, block, parent, view, nil, nil)
	}

	// At this point, the block template must be building on the parent of the
	// current tip due to the previous checks, so undo the transactions and
	// spend information for the tip block to reach the point of view of the
	// block template.
	view := NewUtxoViewpoint(b.utxoCache)
	view.SetBestHash(&tip.hash)
	tipBlock, err := b.fetchMainChainBlockByNode(tip)
	if err != nil {
		return err
	}
	parent, err := b.fetchMainChainBlockByNode(tip.parent)
	if err != nil {
		return err
	}

	// Load all of the spent txos for the tip block from the spend journal.
	isTreasuryEnabled, err := b.isTreasuryAgendaActive(tip.parent)
	if err != nil {
		return err
	}
	var stxos []spentTxOut
	err = b.db.View(func(dbTx database.Tx) error {
		stxos, err = dbFetchSpendJournalEntry(dbTx, tipBlock, isTreasuryEnabled)
		return err
	})
	if err != nil {
		return err
	}

	// Update the view to unspend all of the spent txos and remove the utxos
	// created by the tip block.  Also, if the block votes against its parent,
	// reconnect all of the regular transactions.
	isParentTreasuryEnabled, err := b.isTreasuryAgendaActive(grandparent(tip))
	if err != nil {
		return err
	}
	err = view.disconnectBlock(b.chainParams, tipBlock, parent, stxos,
		isTreasuryEnabled, isParentTreasuryEnabled)
	if err != nil {
		return err
	}

	// The view is now from the point of view of the parent of the current tip
	// block.  Ensure the block template can be connected without violating any
	// rules.
	return b.checkConnectBlock(newNode, block, parent, view, nil, nil)
}

// checkTicketExhaustion ensures that extending the provided block with a block
// that contains the specified number of ticket purchases will not result in
// a chain that is unrecoverable due to inevitable ticket exhaustion.  This
// scenario happens when the number of live tickets drops below the number of
// tickets that is needed to reach the next block at which any outstanding
// immature ticket purchases that would provide the necessary live tickets
// mature.
//
// This function is safe for concurrent access.
func (b *BlockChain) checkTicketExhaustion(prevNode *blockNode, ticketPurchases uint8) error {
	// Nothing to do if the chain is not far enough along where ticket
	// exhaustion could be an issue.
	//
	// Note that the +1 added to the ticket maturity is because the lottery for
	// each block selects tickets from the state of the pool as of the previous
	// block and the first votes are required to be included at stake validation
	// height, which means the tickets need to be live as of one block prior.
	//
	// Another way to look at it is that matured tickets do not become eligible
	// for selection until the block AFTER the maturity period.
	nextHeight := prevNode.height + 1
	stakeValidationHeight := b.chainParams.StakeValidationHeight
	ticketMaturity := int64(b.chainParams.TicketMaturity)
	if nextHeight+ticketMaturity+1 < stakeValidationHeight {
		return nil
	}

	// Calculate the final pool size of live tickets after the ticket maturity
	// period relative to the next block height.
	//
	// Note that the pool size in the block header indicates the pool size
	// BEFORE applying the block, so this adjusts the final pool size
	// accordingly by adding any tickets that matured in said previous block as
	// well as subtracting tickets consumed by votes if at least at stake
	// validation height.  This is why both the call to sum purchased tickets
	// and the number of voting blocks in the maturity period are one more than
	// might otherwise be expected.
	//
	// In addition, adjust the pool size for all tickets that will mature during
	// the ticket maturity interval, which includes any tickets purchased in the
	// block that is extending the block being checked, as well as all votes
	// that will consume tickets.
	finalPoolSize := int64(prevNode.poolSize)
	finalPoolSize += b.sumPurchasedTickets(prevNode, ticketMaturity+1)
	finalPoolSize += int64(ticketPurchases)
	votingBlocksInMaturityPeriod := ticketMaturity + 2
	if prevNode.height < stakeValidationHeight {
		nonVotingBlocks := stakeValidationHeight - prevNode.height
		votingBlocksInMaturityPeriod -= nonVotingBlocks
	}
	votesPerBlock := int64(b.chainParams.TicketsPerBlock)
	finalPoolSize -= votingBlocksInMaturityPeriod * votesPerBlock

	// Ensure that the final pool of live tickets after the ticket maturity
	// period will have enough tickets to prevent becoming unrecoverable.
	if finalPoolSize < votesPerBlock {
		purchasesNeeded := votesPerBlock - finalPoolSize
		str := fmt.Sprintf("extending block %s (height %d) with a block that "+
			"contains fewer than %d ticket purchase(s) would result in an "+
			"unrecoverable chain due to ticket exhaustion", prevNode.hash,
			prevNode.height, purchasesNeeded)
		return ruleError(ErrTicketExhaustion, str)
	}

	return nil
}

// CheckTicketExhaustion ensures that extending the block associated with the
// provided hash with a block that contains the specified number of ticket
// purchases will not result in a chain that is unrecoverable due to inevitable
// ticket exhaustion.  This scenario happens when the number of live tickets
// drops below the number of tickets that is needed to reach the next block at
// which any outstanding immature ticket purchases that would provide the
// necessary live tickets mature.
//
// This function is safe for concurrent access.
func (b *BlockChain) CheckTicketExhaustion(hash *chainhash.Hash, ticketPurchases uint8) error {
	node := b.index.LookupNode(hash)
	if node == nil {
		return unknownBlockError(hash)
	}

	return b.checkTicketExhaustion(node, ticketPurchases)
}
