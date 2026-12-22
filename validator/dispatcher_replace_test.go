package validator_test

import (
	"context"
	"testing"

	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/starknet-staking-v2/validator/types"
	"github.com/NethermindEth/starknet.go/rpc"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// The rules of the sequencer's mempool: a pending transaction is only replaced by one with the
// same nonce if both the tip and the max L2 gas price are at least 10% higher.
type fakeMempool struct {
	t       *testing.T
	pending *mempoolBid
	hashes  uint64
	calls   int
}

type mempoolBid struct{ tip, price uint64 }

func (b mempoolBid) replaces(pending *mempoolBid) bool {
	return b.tip*10 >= pending.tip*11 && b.price*10 >= pending.price*11
}

func (m *fakeMempool) add(
	_ context.Context, txn *rpc.BroadcastInvokeTxnV3,
) (rpc.AddInvokeTransactionResponse, error) {
	m.calls++
	tip, err := txn.Tip.ToUint64()
	require.NoError(m.t, err)
	price, err := txn.ResourceBounds.L2Gas.MaxPricePerUnit.ToBigInt()
	require.NoError(m.t, err)
	incoming := mempoolBid{tip: tip, price: price.Uint64()}

	if m.pending != nil && !incoming.replaces(m.pending) {
		duplicate := *rpc.ErrInvalidTransactionNonce
		duplicate.Data = rpc.StringErrData(
			"MempoolError(DuplicateNonce { address: 0x123, nonce: Nonce(0x1) })",
		)

		return rpc.AddInvokeTransactionResponse{}, &duplicate
	}
	m.pending = &incoming
	m.hashes++

	return rpc.AddInvokeTransactionResponse{Hash: new(felt.Felt).SetUint64(m.hashes)}, nil
}

func pricedTxn() rpc.BroadcastInvokeTxnV3 {
	txn := attestTxn()
	txn.Tip = "0x3e8"
	txn.Nonce = new(felt.Felt).SetUint64(1)

	return txn
}

func pricedEstimate() rpc.FeeEstimation {
	estimate := feeEstimate()
	estimate.L2GasPrice = new(felt.Felt).SetUint64(1000)

	return estimate
}

func TestDispatchReplacesStuckTransaction(t *testing.T) {
	const blocks = 25
	blockHash := types.BlockHash(*new(felt.Felt).SetUint64(0xb10c))

	received := &rpc.TxnStatusResult{FinalityStatus: rpc.TxnStatusReceived}
	testCases := []struct {
		name      string
		status    *rpc.TxnStatusResult
		statusErr error
		// A transaction from another instance that already takes the nonce
		pending  *mempoolBid
		replaced bool
		// Missed attestations recorded at the end of the window
		failures int
	}{
		{name: "status RECEIVED", status: received, replaced: true, failures: 1},
		{name: "status unknown", statusErr: rpc.ErrHashNotFound, replaced: true},
		{
			name:     "sent by another instance",
			status:   received,
			pending:  &mempoolBid{tip: 1000, price: 1500},
			replaced: true,
			failures: 1,
		},
		{
			name:     "status PRE_CONFIRMED",
			status:   &rpc.TxnStatusResult{FinalityStatus: rpc.TxnStatusPreConfirmed},
			failures: 1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mempool := &fakeMempool{t: t, pending: tc.pending}
			var initial mempoolBid
			mockSigner, balanceChecked := newAttestSigner(t)
			mockSigner.EXPECT().BuildAttestTransaction(gomock.Any(), &blockHash).
				DoAndReturn(func(
					context.Context, *types.BlockHash,
				) (rpc.BroadcastInvokeTxnV3, error) {
					return pricedTxn(), nil
				}).AnyTimes()
			mockSigner.EXPECT().SignTransaction(gomock.Any(), gomock.Any()).
				Return(nil, nil).AnyTimes()
			mockSigner.EXPECT().EstimateFee(gomock.Any(), gomock.Any()).
				Return(pricedEstimate(), nil).AnyTimes()
			mockSigner.EXPECT().InvokeTransaction(gomock.Any(), gomock.Any()).
				DoAndReturn(mempool.add).AnyTimes()
			mockSigner.EXPECT().TransactionStatus(gomock.Any(), gomock.Any()).
				Return(tc.status, tc.statusErr).AnyTimes()
			tracer := new(attestTracer)
			dispatcher, stop := startDispatcher(t, mockSigner, tracer)

			for i := range blocks {
				sendEvent(t, dispatcher.DoAttest, types.DoAttest{BlockHash: blockHash})
				if i == 1 {
					initial = *mempool.pending
				}
			}
			sendEvent(t, dispatcher.EndOfWindow, struct{}{})
			stop()
			waitBalanceCheck(t, balanceChecked)
			require.Equal(t, tc.failures, tracer.failures)

			if !tc.replaced {
				require.Equal(t, 1, mempool.calls)

				return
			}
			require.Greater(t, mempool.pending.tip, initial.tip, "not replaced")
			require.Greater(t, mempool.pending.price, initial.price, "not replaced")
			// Fees must not run away
			require.LessOrEqual(t, mempool.pending.tip, initial.tip*2)
		})
	}
}
