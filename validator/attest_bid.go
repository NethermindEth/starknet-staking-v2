package validator

import (
	"math"
	"math/big"
	"strings"

	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/starknet.go/rpc"
)

// Minimum increase, in percent, that the sequencer's mempool requires on both the tip and
// the max L2 gas price to replace a pending transaction that has the same nonce.
const feeEscalationPercentage = 10

// attestBid has the nonce of a transaction and the fees that the mempool compares when
// replacing it.
type attestBid struct {
	nonce      felt.Felt
	tip        uint64
	l2GasPrice *big.Int
}

// bidOf returns nil if the transaction has no valid nonce, tip or max L2 gas price.
func bidOf(txn *rpc.BroadcastInvokeTxnV3) *attestBid {
	if txn.Nonce == nil || txn.ResourceBounds == nil {
		return nil
	}
	tip, err := txn.Tip.ToUint64()
	if err != nil {
		return nil
	}
	l2GasPrice, err := txn.ResourceBounds.L2Gas.MaxPricePerUnit.ToBigInt()
	if err != nil {
		return nil
	}

	return &attestBid{nonce: *txn.Nonce, tip: tip, l2GasPrice: l2GasPrice}
}

// raiseFees makes sure that the fees of the transaction are high enough to replace a
// pending transaction sent with the `previous` bid. Fees already high enough are kept.
func raiseFees(txn *rpc.BroadcastInvokeTxnV3, previous *attestBid) {
	current := bidOf(txn)
	if current == nil || !current.nonce.Equal(&previous.nonce) {
		return
	}

	minTip := escalate(new(big.Int).SetUint64(previous.tip))
	if !minTip.IsUint64() {
		minTip.SetUint64(math.MaxUint64)
	}
	if minTip.Uint64() > current.tip {
		txn.Tip = rpc.U64("0x" + minTip.Text(16)) //nolint:mnd // Hexadecimal
	}

	minPrice := escalate(previous.l2GasPrice)
	if minPrice.Cmp(current.l2GasPrice) > 0 {
		txn.ResourceBounds.L2Gas.MaxPricePerUnit = rpc.U128(
			"0x" + minPrice.Text(16), //nolint:mnd // Hexadecimal
		)
	}
}

// escalate rounds up, just like the mempool does.
func escalate(value *big.Int) *big.Int {
	const percent = 100

	result := new(big.Int).Mul(value, big.NewInt(percent+feeEscalationPercentage))
	result.Add(result, big.NewInt(percent-1))

	return result.Div(result, big.NewInt(percent))
}

// isNonceTaken tells if a transaction was rejected because the mempool already has one with
// the same nonce. There is no RPC error code for it, so the sequencer's message is checked.
func isNonceTaken(err error) bool {
	message := err.Error()
	for _, reason := range []string{
		"DuplicateNonce",
		"Duplicate nonce",
		rpc.ErrDuplicateTx.Message,
		rpc.ErrReplacementTransactionUnderpriced.Message,
	} {
		if strings.Contains(message, reason) {
			return true
		}
	}

	return false
}
