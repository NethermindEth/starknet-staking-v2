package validator

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/NethermindEth/juno/utils/log"
	"github.com/NethermindEth/starknet-staking-v2/validator/config"
	"github.com/NethermindEth/starknet-staking-v2/validator/metrics"
	signerP "github.com/NethermindEth/starknet-staking-v2/validator/signer"
	"github.com/NethermindEth/starknet-staking-v2/validator/types"
	"github.com/NethermindEth/starknet.go/client"
	"github.com/NethermindEth/starknet.go/rpc"
	"github.com/cockroachdb/errors"
	"github.com/sourcegraph/conc"
	"go.uber.org/zap"
)

// The current version of the validator tool.  This is set at build time
var Version string = "dev"

const (
	wsDialRetryDelay    = 5 * time.Second
	resubscribeMinDelay = time.Second
	resubscribeMaxDelay = 30 * time.Second
)

var (
	errReorg             = errors.New("reorg notification")
	errSubscriptionEnded = errors.New("WS subscription ended")
)

type Validator struct {
	provider *rpc.Provider
	// Nil when the sync check is disabled
	chainHead ChainHeadReader
	signer    signerP.Signer
	logger    log.Logger

	rewardSigner signerP.RewardSigner

	// Used to initiate a websocket connection later on
	wsProvider string
}

func New(
	ctx context.Context,
	conf *config.Config,
	snConfig *config.StarknetConfig,
	logger log.Logger,
) (Validator, error) {
	v, err := newValidator(ctx, conf, snConfig, logger)

	return v, redactErrorURLs(err)
}

func newValidator(
	ctx context.Context,
	conf *config.Config,
	snConfig *config.StarknetConfig,
	logger log.Logger,
) (Validator, error) {
	if err := checkWSProviderURL(conf.Provider.WS); err != nil {
		return Validator{}, err
	}

	provider, err := NewProvider(ctx, conf.Provider.HTTP, logger)
	if err != nil {
		return Validator{}, err
	}

	var chainHead ChainHeadReader
	if conf.SyncCheckEnabled() {
		chainHead, err = waitForSyncedNode(ctx, provider, logger)
		if err != nil {
			return Validator{}, err
		}
	}

	var signer signerP.Signer
	if conf.Signer.IsExternal() {
		externalSigner, err := signerP.NewExternalSigner(
			ctx,
			provider,
			logger,
			&conf.Signer,
			&snConfig.ContractAddresses,
		)
		if err != nil {
			return Validator{}, markIfTransient(
				fmt.Errorf("failed to connect to external signer: %w", err),
			)
		}
		signer = &externalSigner
		logger.Info(
			"using external signer",
			zap.String("externalSignerURL", redactURL(conf.Signer.ExternalURL)),
		)
	} else {
		internalSigner, err := signerP.NewInternalSigner(
			ctx,
			provider,
			logger,
			&conf.Signer,
			&snConfig.ContractAddresses,
		)
		if err != nil {
			return Validator{}, markIfTransient(
				fmt.Errorf("failed to initialise internal signer: %w", err),
			)
		}
		signer = &internalSigner
		logger.Info("using internal signer")
	}

	logger.Info(
		"Validation contracts",
		zap.String("stakingContractAddress", signer.ValidationContracts().Staking.String()),
		zap.String("attestContractAddress", signer.ValidationContracts().Attest.String()),
	)

	var rewardSigner signerP.RewardSigner
	if conf.Reward.IsSet() {
		epochInfo, err := signerP.FetchEpochInfo(ctx, signer)
		if err != nil {
			return Validator{}, markIfTransient(
				fmt.Errorf("failed to fetch staking address from epoch info: %w", err),
			)
		}

		rewardSigner, err = signerP.NewRewardSigner(
			ctx,
			provider,
			logger,
			&conf.Reward,
			&snConfig.ContractAddresses,
			&epochInfo.StakerAddress,
			conf.Reward.IsExternal(),
		)
		if err != nil {
			return Validator{}, markIfTransient(
				fmt.Errorf("failed to initialise reward signer: %w", err),
			)
		}

		logger.Info(
			"Reward auto-claiming enabled",
			zap.String("rewardAddress", rewardSigner.Address().String()),
		)
	}

	return Validator{
		provider:     provider,
		chainHead:    chainHead,
		signer:       signer,
		logger:       logger,
		rewardSigner: rewardSigner,
		wsProvider:   conf.Provider.WS,
	}, nil
}

// Waits for the node to be synced with the chain head reported by the sequencer, and
// returns the reader of that chain head. It fails on a chain with no known feeder
// gateway, where the chain head cannot be read
func waitForSyncedNode(
	ctx context.Context, provider *rpc.Provider, logger log.Logger,
) (ChainHeadReader, error) {
	chainID, err := provider.ChainID(ctx)
	if err != nil {
		return nil, markIfTransient(fmt.Errorf("failed to fetch the chain id: %w", err))
	}

	chainHead := NewChainHeadReader(chainID)
	if chainHead == nil {
		return nil, fmt.Errorf(
			"the sync check is not available for chain id %q (the feeder gateway is known "+
				"only for %s): disable --sync-check",
			chainID,
			strings.Join(slices.Sorted(maps.Keys(feederURLs)), " and "),
		)
	}

	logger.Info(
		"checking that the node is synced with the chain head",
		zap.Stringer("feederGateway", feederURLs[chainID]),
	)
	if err := WaitUntilSynced(ctx, provider, chainHead, logger); err != nil {
		return nil, markIfTransient(fmt.Errorf("waiting for node to sync: %w", err))
	}

	return chainHead, nil
}

func (v *Validator) ChainID(ctx context.Context) string {
	chainID, err := v.provider.ChainID(ctx)
	// This shouldn't ever happened because the chainID query is done during the validator
	// initialization with `New`. After that the value is cached, so we are just accessing
	// a property at this point
	if err != nil {
		panic(err)
	}

	return chainID
}

// Main execution loop of the program. Listens to the blockchain and sends
// attest invoke when it's the right time
func (v *Validator) Attest(
	ctx context.Context,
	maxRetries types.Retries,
	balanceThreshold float64,
	maxTip uint64,
	tracer metrics.Tracer,
) error {
	// Initial check of the account balance
	go CheckBalance(ctx, v.signer, v.rewardSigner, balanceThreshold, v.logger, tracer)

	// Create the event dispatcher
	dispatcher := NewEventDispatcher[signerP.Signer](maxTip)
	wg := conc.NewWaitGroup()
	wg.Go(func() {
		dispatcher.Dispatch(ctx, v.signer, v.rewardSigner, balanceThreshold, v.logger, tracer)
		v.logger.Debug("Dispatch method finished")
	})
	defer wg.Wait()
	defer close(dispatcher.PrepareAttest)

	// Stopped before waiting for the goroutines, since it only ends with its context
	monitorCtx, stopMonitor := context.WithCancel(ctx)
	defer stopMonitor()
	// Only with the sync check enabled
	if v.chainHead != nil {
		wg.Go(func() {
			NewSyncMonitor(v.provider, v.chainHead, v.logger, tracer).Run(monitorCtx)
		})
	}

	return redactErrorURLs(RunBlockHeaderWatcher(
		ctx, v.wsProvider, v.logger, v.signer, &dispatcher, maxRetries, wg, tracer,
	))
}

func RunBlockHeaderWatcher[S signerP.Signer](
	ctx context.Context,
	wsProviderURL string,
	logger log.Logger,
	signer S,
	dispatcher *EventDispatcher[S],
	maxRetries types.Retries,
	wg *conc.WaitGroup,
	tracer metrics.Tracer,
) error {
	cleanUp := func(wsProvider *rpc.WsProvider, headersFeed chan *rpc.BlockHeader) {
		wsProvider.Close()
		close(headersFeed)
	}

	shownWSURL := redactURL(wsProviderURL)
	retries := maxRetries
	failedSubscriptions := 0
	for {
		wsProvider, headersFeed, clientSubscription, err := SubscribeToBlockHeaders(
			ctx, wsProviderURL, logger,
		)
		if err != nil {
			// A dial failing because the validator is stopping is not retried
			if ctx.Err() != nil {
				return nil //nolint:nilerr // Stopping is not a failure of the watcher
			}
			if retries.IsZero() {
				return err
			}
			logger.Error(
				"cannot connect to ws provider",
				zap.String("wsProviderURL", shownWSURL),
				zap.Error(redactErrorURLs(err)),
				zap.String("retriesLeft", retries.String()),
			)
			retries.Sub()
			Sleep(wsDialRetryDelay)

			continue
		}

		highestBefore, processedBefore := dispatcher.progress.highestBlock()
		var endErr error
		processingDone := make(chan error, 1)
		wg.Go(func() {
			processingDone <- ProcessBlockHeaders(
				ctx,
				headersFeed,
				signer,
				logger,
				dispatcher,
				maxRetries,
				tracer,
			)
		})

		select {
		case <-ctx.Done():
			wg.Wait()

			return nil
		case endErr = <-clientSubscription.Err():
			logSubscriptionError(logger, shownWSURL, endErr)
		case reorgEvent, ok := <-clientSubscription.Reorg():
			if ok {
				logger.Info(
					"reorg detected. Restarting WS subscription...",
					zap.Uint64("startBlock", reorgEvent.StartBlockNum),
					zap.Uint64("endBlock", reorgEvent.EndBlockNum),
				)
				endErr = errReorg
			} else {
				endErr = subscriptionEndError(clientSubscription)
				logSubscriptionError(logger, shownWSURL, endErr)
			}
		case err := <-processingDone:
			cleanUp(wsProvider, headersFeed)

			return fmt.Errorf("processing block headers: %w", err)
		}
		cleanUp(wsProvider, headersFeed)
		if stop, err := waitForProcessing(ctx, wg, processingDone); stop {
			return err
		}

		highestAfter, processedAfter := dispatcher.progress.highestBlock()
		if processedAfter && (!processedBefore || highestAfter > highestBefore) {
			retries = maxRetries
			failedSubscriptions = 0

			continue
		}
		if retries.IsZero() {
			return errors.Errorf(
				"WS subscription to %s ended %d times in a row without a new block header: %w",
				shownWSURL, failedSubscriptions+1, endErr,
			)
		}
		failedSubscriptions++
		delay := resubscribeDelay(failedSubscriptions)
		logger.Warn(
			"WS subscription ended without a new block header. Resubscribing in "+
				delay.String(),
			zap.String("wsProviderURL", shownWSURL),
			zap.String("retriesLeft", retries.String()),
		)
		retries.Sub()
		Sleep(delay)
	}
}

func waitForProcessing(
	ctx context.Context, wg *conc.WaitGroup, processingDone <-chan error,
) (bool, error) {
	select {
	case <-ctx.Done():
		wg.Wait()

		return true, nil
	case err := <-processingDone:
		if err != nil {
			return true, fmt.Errorf("processing block headers: %w", err)
		}

		return false, nil
	}
}

func logSubscriptionError(logger log.Logger, wsProviderURL string, err error) {
	logger.Error(
		"client subscription error",
		zap.String("wsProviderURL", wsProviderURL),
		zap.Error(redactErrorURLs(err)),
	)
}

func subscriptionEndError(clientSubscription *client.ClientSubscription) error {
	select {
	case err := <-clientSubscription.Err():
		if err != nil {
			return err
		}
	default:
	}

	return errSubscriptionEnded
}

func resubscribeDelay(failedSubscriptions int) time.Duration {
	delay := resubscribeMinDelay
	for range failedSubscriptions - 1 {
		delay *= 2
		if delay >= resubscribeMaxDelay {
			return resubscribeMaxDelay
		}
	}

	return delay
}

func ProcessBlockHeaders[Account signerP.Signer](
	ctx context.Context,
	headersFeed chan *rpc.BlockHeader,
	account Account,
	logger log.Logger,
	dispatcher *EventDispatcher[Account],
	maxRetries types.Retries,
	tracer metrics.Tracer,
) error {
	noEpochSwitch := func(*types.EpochInfo, *types.EpochInfo) bool { return true }
	epochInfo, attestInfo, err := FetchEpochAndAttestInfoWithRetry(
		ctx, account, logger, nil, noEpochSwitch, maxRetries, "at app startup", tracer,
	)
	if err != nil {
		return err
	}

	SetTargetBlockHashIfExists(ctx, account, logger, &attestInfo)

	if dispatcher.progress.newEpoch(epochInfo.EpochID) {
		logNewEpoch(&epochInfo, &attestInfo, logger)
	}
	tracer.UpdateEpochInfo(&epochInfo, attestInfo.TargetBlock.Uint64())

	for block := range headersFeed {
		if !dispatcher.progress.addBlock(block.Number) {
			logger.Debug("block header already processed, skipping it",
				zap.Uint64("blockNumber", block.Number),
			)

			continue
		}
		tracer.UpdateLatestBlockNumber(block.Number)

		// todo(rdr): look for some nice way of refactoring this if/else blocks
		if block.Number >= uint64(epochInfo.StartingBlock)+epochInfo.EpochLen {
			prevEpochInfo := epochInfo
			epochInfo, attestInfo, err = FetchEpochAndAttestInfoWithRetry(
				ctx,
				account,
				logger,
				&prevEpochInfo,
				CorrectEpochSwitch,
				maxRetries,
				strconv.FormatUint(prevEpochInfo.EpochID+1, 10),
				tracer,
			)
			if err != nil {
				return err
			}
			if dispatcher.progress.newEpoch(epochInfo.EpochID) {
				logNewEpoch(&epochInfo, &attestInfo, logger)
			}
			// Update epoch info metrics
			tracer.UpdateEpochInfo(&epochInfo, attestInfo.TargetBlock.Uint64())
		}
		logBlock(block.Number, &epochInfo, &attestInfo, logger)
		if uint64(attestInfo.TargetBlock) == block.Number {
			attestInfo.TargetBlockHash = types.BlockHash(*block.Hash)
			logger.Info(
				"Target block reached",
				zap.String("targetBlockHash", block.Hash.String()),
			)
			dispatcher.PrepareAttest <- types.PrepareAttest{
				BlockHash: attestInfo.TargetBlockHash,
			}
		}

		blockNum := types.BlockNumber(block.Number)
		switch {
		case blockNum >= attestInfo.TargetBlock &&
			// From [target block, window start), make sure to prepare the transaction
			blockNum < attestInfo.WindowStart-1:
			dispatcher.PrepareAttest <- types.PrepareAttest{
				BlockHash: attestInfo.TargetBlockHash,
			}
		case blockNum >= attestInfo.WindowStart-1 &&
			// from [window start, window end), make sure the attestation is done
			blockNum < attestInfo.WindowEnd:
			dispatcher.DoAttest <- types.DoAttest{
				BlockHash: attestInfo.TargetBlockHash,
			}
		case blockNum == attestInfo.WindowEnd:
			dispatcher.EndOfWindow <- struct{}{}
		}
	}

	return nil
}

func SetTargetBlockHashIfExists[Account signerP.Signer](
	ctx context.Context,
	account Account,
	logger log.Logger,
	attestInfo *types.AttestInfo,
) {
	targetBlockNumber := attestInfo.TargetBlock.Uint64()
	res, err := account.BlockWithTxHashes(ctx, rpc.WithBlockNumber(targetBlockNumber))

	// If no error, then target block already exists
	if err == nil {
		if block, ok := res.(*rpc.BlockTxHashes); ok {
			attestInfo.TargetBlockHash = types.BlockHash(*block.Hash)
			logger.Info(
				"target block already exists. Registering block hash.",
				zap.Uint64("targetBlock", attestInfo.TargetBlock.Uint64()),
			)
		}
	}
}

const epochFetchWarnEvery = 10

func FetchEpochAndAttestInfoWithRetry[Signer signerP.Signer](
	ctx context.Context,
	signer Signer,
	logger log.Logger,
	prevEpoch *types.EpochInfo,
	isEpochSwitchCorrect func(prevEpoch *types.EpochInfo, newEpoch *types.EpochInfo) bool,
	maxRetries types.Retries,
	newEpochID string,
	tracer metrics.Tracer,
) (types.EpochInfo, types.AttestInfo, error) {
	// storing the initial value for error reporting
	totalRetryAmount := maxRetries.String()
	failedAttempts := 0

	newEpoch, newAttestInfo, err := signerP.FetchEpochAndAttestInfo(ctx, signer, logger)
	for err != nil || !isEpochSwitchCorrect(prevEpoch, &newEpoch) {
		failedAttempts++
		tracer.RecordEpochInfoFetchFailure()
		if maxRetries.IsZero() {
			break
		}
		logEpochFetchRetry(logger, failedAttempts, &maxRetries, err, prevEpoch, &newEpoch)

		Sleep(time.Second)

		newEpoch, newAttestInfo, err = signerP.FetchEpochAndAttestInfo(ctx, signer, logger)
		maxRetries.Sub()
	}

	if err != nil {
		return types.EpochInfo{},
			types.AttestInfo{},
			errors.Errorf(
				"failed to fetch epoch info after %s retries. Epoch id: %s. Error: %w",
				totalRetryAmount,
				newEpochID,
				err,
			)
	}
	if !isEpochSwitchCorrect(prevEpoch, &newEpoch) {
		return types.EpochInfo{},
			types.AttestInfo{},
			errors.Errorf("wrong epoch switch after %s retries from epoch:\n%s\nTo epoch:\n%s",
				totalRetryAmount,
				prevEpoch.String(),
				newEpoch.String(),
			)
	}
	if failedAttempts > 0 {
		logger.Info(
			"fetched epoch info after failed attempts. Resuming block processing",
			zap.Uint64("epochID", newEpoch.EpochID),
			zap.Int("failedAttempts", failedAttempts),
		)
	}

	return newEpoch, newAttestInfo, nil
}

func logEpochFetchRetry(
	logger log.Logger,
	failedAttempts int,
	retriesLeft *types.Retries,
	err error,
	prevEpoch, newEpoch *types.EpochInfo,
) {
	logFn := logger.Debug
	if failedAttempts%epochFetchWarnEvery == 1 {
		logFn = logger.Warn
	}

	fields := []zap.Field{
		zap.Int("failedAttempts", failedAttempts),
		zap.String("retriesLeft", retriesLeft.String()),
	}
	if prevEpoch != nil {
		fields = append(fields, zap.Uint64("epochID", prevEpoch.EpochID+1))
	}
	if err != nil {
		fields = append(fields, zap.Error(redactErrorURLs(err)))
		logFn("failed to fetch epoch info, block headers are not processed. Retrying in 1s",
			fields...)

		return
	}
	fields = append(fields, zap.Reflect("fromEpoch", prevEpoch), zap.Reflect("toEpoch", newEpoch))
	logFn("wrong epoch switch, block headers are not processed. Retrying in 1s", fields...)
}

func CorrectEpochSwitch(prevEpoch, newEpoch *types.EpochInfo) bool {
	return newEpoch.EpochID == prevEpoch.EpochID+1 &&
		newEpoch.StartingBlock.Uint64() == prevEpoch.StartingBlock.Uint64()+prevEpoch.EpochLen
}
