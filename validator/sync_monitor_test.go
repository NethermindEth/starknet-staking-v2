package validator_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NethermindEth/juno/utils/log"
	"github.com/NethermindEth/starknet-staking-v2/mocks"
	"github.com/NethermindEth/starknet-staking-v2/validator"
	"github.com/NethermindEth/starknet-staking-v2/validator/config"
	"github.com/NethermindEth/starknet-staking-v2/validator/metrics"
	"github.com/NethermindEth/starknet-staking-v2/validator/types"
	"github.com/NethermindEth/starknet.go/client/rpcerr"
	"github.com/NethermindEth/starknet.go/rpc"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// Records the blocks behind updates, ignoring the rest
type blocksBehindTracer struct {
	metrics.NoOpMetrics

	updates []uint64
}

func (b *blocksBehindTracer) UpdateNodeBlocksBehind(blocks uint64) {
	b.updates = append(b.updates, blocks)
}

func TestSyncMonitor(t *testing.T) {
	const (
		behindLine   = "node is behind the chain head. Attestations may be late or missed"
		caughtUpLine = "node caught up with the chain head"
		failedLine   = "failed to check if the node is synced"
		errorField   = "error"
		chainHead    = 350
	)

	newMonitor := func(t *testing.T, head *fakeChainHead) (
		*validator.SyncMonitor, *mocks.MockRPCProvider, *blocksBehindTracer, *observer.ObservedLogs,
	) {
		t.Helper()

		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		tracer := new(blocksBehindTracer)
		core, logs := observer.New(zapcore.InfoLevel)
		monitor := validator.NewSyncMonitor(
			provider, head, log.NewZapLoggerWithCore(core), tracer,
		)

		return monitor, provider, tracer, logs
	}

	syncedNodes := []struct {
		name           string
		latestBlock    uint64
		expectedBehind uint64
	}{
		{name: "Node synced", latestBlock: 350, expectedBehind: 0},
		{name: "Node behind by less than the threshold", latestBlock: 341, expectedBehind: 9},
		{name: "Node ahead of the chain head", latestBlock: 400, expectedBehind: 0},
	}
	for _, tc := range syncedNodes {
		t.Run(tc.name, func(t *testing.T) {
			head := &fakeChainHead{blocks: []uint64{chainHead}}
			monitor, provider, tracer, logs := newMonitor(t, head)
			provider.EXPECT().BlockHashAndNumber(gomock.Any()).
				Return(nodeBlock(tc.latestBlock), nil)

			monitor.Check(t.Context())

			require.Equal(t, []uint64{tc.expectedBehind}, tracer.updates)
			require.Empty(t, logs.All())
		})
	}

	t.Run("Node behind for a while, then caught up", func(t *testing.T) {
		head := &fakeChainHead{blocks: []uint64{chainHead}}
		monitor, provider, tracer, logs := newMonitor(t, head)
		const behindPolls = 6
		gomock.InOrder(
			provider.EXPECT().BlockHashAndNumber(gomock.Any()).
				Return(nodeBlock(100), nil).Times(behindPolls),
			provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nodeBlock(350), nil),
		)

		for range behindPolls + 1 {
			monitor.Check(t.Context())
		}

		require.Equal(t, []uint64{250, 250, 250, 250, 250, 250, 0}, tracer.updates)
		entries := logs.All()
		require.Len(t, entries, 3)
		for _, entry := range entries[:2] {
			require.Equal(t, zapcore.WarnLevel, entry.Level)
			require.Equal(t, behindLine, entry.Message)
			require.Equal(t, map[string]any{
				"currentBlock": uint64(100),
				"highestBlock": uint64(350),
				"blocksBehind": uint64(250),
			}, entry.ContextMap())
		}
		require.Equal(t, zapcore.InfoLevel, entries[2].Level)
		require.Equal(t, caughtUpLine, entries[2].Message)
		require.Equal(t, map[string]any{"blocksBehind": uint64(0)}, entries[2].ContextMap())
	})

	t.Run("Node behind by the threshold", func(t *testing.T) {
		head := &fakeChainHead{blocks: []uint64{chainHead}}
		monitor, provider, tracer, logs := newMonitor(t, head)
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nodeBlock(340), nil)

		monitor.Check(t.Context())

		require.Equal(t, []uint64{10}, tracer.updates)
		entries := logs.All()
		require.Len(t, entries, 1)
		require.Equal(t, behindLine, entries[0].Message)
	})

	t.Run("Node with no blocks yet", func(t *testing.T) {
		head := &fakeChainHead{blocks: []uint64{chainHead}}
		monitor, provider, tracer, logs := newMonitor(t, head)
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).
			Return(nil, &rpcerr.RPCError{Code: 32, Message: "There are no blocks"})

		monitor.Check(t.Context())

		require.Equal(t, []uint64{chainHead}, tracer.updates)
		entries := logs.All()
		require.Len(t, entries, 1)
		require.Equal(t, behindLine, entries[0].Message)
		require.Equal(t, map[string]any{
			"currentBlock": uint64(0),
			"highestBlock": uint64(chainHead),
			"blocksBehind": uint64(chainHead),
		}, entries[0].ContextMap())
	})

	t.Run("Node request fails", func(t *testing.T) {
		head := &fakeChainHead{blocks: []uint64{chainHead}}
		monitor, provider, tracer, logs := newMonitor(t, head)
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nil, errors.New("boom"))

		monitor.Check(t.Context())

		require.Empty(t, tracer.updates)
		require.Zero(t, head.requests)
		entries := logs.All()
		require.Len(t, entries, 1)
		require.Equal(t, zapcore.WarnLevel, entries[0].Level)
		require.Equal(t, failedLine, entries[0].Message)
		require.Equal(t, map[string]any{errorField: "boom"}, entries[0].ContextMap())
	})

	t.Run("Node never answers", func(t *testing.T) {
		validator.UseSyncNodeTimeout(t, 20*time.Millisecond)
		head := &fakeChainHead{blocks: []uint64{chainHead}}
		monitor, provider, tracer, logs := newMonitor(t, head)
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).DoAndReturn(
			func(ctx context.Context) (*rpc.BlockHashAndNumberOutput, error) {
				<-ctx.Done()

				return nil, ctx.Err()
			},
		)

		monitor.Check(hangGuard(t))

		require.Empty(t, tracer.updates)
		require.Zero(t, head.requests)
		entries := logs.All()
		require.Len(t, entries, 1)
		require.Equal(t, zapcore.WarnLevel, entries[0].Level)
		require.Equal(t, failedLine, entries[0].Message)
		require.Equal(t, map[string]any{
			errorField: "no answer from the node after 20ms: context deadline exceeded",
		}, entries[0].ContextMap())
	})

	t.Run("Node request fails with the node URL in the error", func(t *testing.T) {
		const apiKey = "0123456789abcdef0123456789abcdef"
		head := &fakeChainHead{blocks: []uint64{chainHead}}
		monitor, provider, _, logs := newMonitor(t, head)
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nil, errors.New(
			`-32603 The error is not a valid RPC error: Post "http://node/v3/`+apiKey+`": EOF`,
		))

		monitor.Check(t.Context())

		// The URL of the node can hold an API key, which is not logged
		entries := logs.All()
		require.Len(t, entries, 1)
		require.Equal(t, failedLine, entries[0].Message)
		require.Equal(t, map[string]any{
			errorField: `-32603 The error is not a valid RPC error: ` +
				`Post "http://node/v3/REDACTED": EOF`,
		}, entries[0].ContextMap())
	})

	t.Run("Chain head answer with no block", func(t *testing.T) {
		head := &fakeChainHead{blocks: []uint64{chainHead}, noBlock: true}
		monitor, provider, tracer, logs := newMonitor(t, head)
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nodeBlock(100), nil)

		monitor.Check(t.Context())

		// Not recorded as a node that is 0 blocks behind
		require.Empty(t, tracer.updates)
		entries := logs.All()
		require.Len(t, entries, 1)
		require.Equal(t, zapcore.WarnLevel, entries[0].Level)
		require.Equal(t, failedLine, entries[0].Message)
		require.Equal(t, map[string]any{
			errorField: "feeder gateway request failed: the answer has no block",
		}, entries[0].ContextMap())
	})

	t.Run("Chain head request fails, then works", func(t *testing.T) {
		// An HTTP client error, whose feeder gateway URL is logged as it is
		head := &fakeChainHead{err: &url.Error{
			Op:  "Get",
			URL: "https://feeder.example/feeder_gateway/get_block?blockNumber=latest",
			Err: errors.New("connection refused"),
		}}
		monitor, provider, tracer, logs := newMonitor(t, head)
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nodeBlock(100), nil).Times(2)

		monitor.Check(t.Context())

		// The check is skipped, so the metric keeps the value it had
		require.Empty(t, tracer.updates)
		entries := logs.All()
		require.Len(t, entries, 1)
		require.Equal(t, zapcore.WarnLevel, entries[0].Level)
		require.Equal(t, failedLine, entries[0].Message)
		require.Equal(t, map[string]any{
			errorField: `feeder gateway request failed: Get ` +
				`"https://feeder.example/feeder_gateway/get_block?blockNumber=latest": ` +
				`connection refused`,
		}, entries[0].ContextMap())

		head.err = nil
		head.blocks = []uint64{chainHead}
		monitor.Check(t.Context())

		require.Equal(t, []uint64{250}, tracer.updates)
		require.Equal(t, behindLine, logs.All()[1].Message)
	})

	failuresAfterCancel := map[string]func(*mocks.MockRPCProvider) *fakeChainHead{
		"Node request fails after the context is cancelled": func(
			provider *mocks.MockRPCProvider,
		) *fakeChainHead {
			provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nil, context.Canceled)

			return &fakeChainHead{blocks: []uint64{chainHead}}
		},
		"Chain head request fails after the context is cancelled": func(
			provider *mocks.MockRPCProvider,
		) *fakeChainHead {
			provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nodeBlock(100), nil)

			return &fakeChainHead{err: context.Canceled}
		},
	}
	for name, setup := range failuresAfterCancel {
		t.Run(name, func(t *testing.T) {
			provider := mocks.NewMockRPCProvider(gomock.NewController(t))
			head := setup(provider)
			tracer := new(blocksBehindTracer)
			core, logs := observer.New(zapcore.InfoLevel)
			monitor := validator.NewSyncMonitor(
				provider, head, log.NewZapLoggerWithCore(core), tracer,
			)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			monitor.Check(ctx)

			require.Empty(t, tracer.updates)
			require.Empty(t, logs.All())
		})
	}

	t.Run("Run stops when the context is cancelled", func(t *testing.T) {
		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).
			Return(nodeBlock(chainHead), nil).AnyTimes()
		head := &fakeChainHead{blocks: []uint64{chainHead}}
		tracer := new(blocksBehindTracer)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		validator.NewSyncMonitor(provider, head, log.NewNopZapLogger(), tracer).Run(ctx)

		require.Equal(t, []uint64{0}, tracer.updates)
	})
}

// Signals when the sync monitor records its first check
type signallingTracer struct {
	blocksBehindTracer

	checked chan struct{}
}

func (s *signallingTracer) UpdateNodeBlocksBehind(blocks uint64) {
	s.blocksBehindTracer.UpdateNodeBlocksBehind(blocks)
	close(s.checked)
}

func TestAttestSyncMonitor(t *testing.T) {
	// The mock node refuses the WS connection, so `Attest` ends once the dial has no
	// retries left. `sleep` runs between the dials. Returns how many times the latest
	// block of the node was requested
	runAttest := func(
		t *testing.T, syncCheck bool, tracer metrics.Tracer, sleep func(time.Duration),
	) int64 {
		t.Helper()

		validatorSleep := validator.Sleep
		validator.Sleep = sleep
		t.Cleanup(func() { validator.Sleep = validatorSleep })

		var latestBlockRequests atomic.Int64
		server := validator.MockRPCServer(t, validator.MockRPC{
			Results: nil,
			CallResults: map[string]string{
				"get_attestation_info_by_operational_address": `["0x789", "0x1", "0xa", "0x1", "0x1"]`,
				"get_staker_info_v1":                          `["0x0", "0x789", "0x456", "0x1", "0x0", "0x0"]`,
			},
			OnWSUpgrade: nil,
			OnRequest: func(method string, _ []json.RawMessage) {
				if method == latestBlockMethod {
					latestBlockRequests.Add(1)
				}
			},
		})
		validator.UseFeeder(t, server.URL)
		conf := config.Config{
			Provider: config.Provider{
				HTTP: server.URL, WS: "ws" + strings.TrimPrefix(server.URL, "http"),
			},
			Signer:    config.Signer{OperationalAddress: "0x456", PrivKey: "0x123"},
			SyncCheck: &syncCheck,
		}
		v, err := validator.New(
			t.Context(), &conf, new(config.StarknetConfig), log.NewNopZapLogger(),
		)
		require.NoError(t, err)
		var wsDialRetries types.Retries
		wsDialRetries.Set(3)

		err = v.Attest(t.Context(), wsDialRetries, 0, 0, tracer)

		require.Error(t, err)

		return latestBlockRequests.Load()
	}

	t.Run("Watches the node with the sync check enabled", func(t *testing.T) {
		tracer := &signallingTracer{checked: make(chan struct{})}
		// Holds the WS dial retries until the monitor has checked the node
		waitForCheck := func(time.Duration) { <-tracer.checked }

		latestBlockRequests := runAttest(t, true, tracer, waitForCheck)

		require.Equal(t, []uint64{0}, tracer.updates)
		// One by the startup check and one by the monitor
		require.Equal(t, int64(2), latestBlockRequests)
	})

	t.Run("Does not watch the node with the sync check disabled", func(t *testing.T) {
		tracer := new(blocksBehindTracer)
		// Long enough for a monitor to check the node, if there was one
		shortSleep := func(time.Duration) { time.Sleep(20 * time.Millisecond) }

		latestBlockRequests := runAttest(t, false, tracer, shortSleep)

		require.Empty(t, tracer.updates)
		require.Zero(t, latestBlockRequests)
	})
}
