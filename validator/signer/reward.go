package signer

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sync/atomic"
	"time"

	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/NethermindEth/starknet-staking-v2/validator/config"
	"github.com/NethermindEth/starknet-staking-v2/validator/constants"
	"github.com/NethermindEth/starknet-staking-v2/validator/metrics"
	"github.com/NethermindEth/starknet-staking-v2/validator/types"
	"github.com/NethermindEth/starknet.go/account"
	"github.com/NethermindEth/starknet.go/rpc"
	"github.com/NethermindEth/starknet.go/utils"
	"go.uber.org/zap"
)

// Layout of the `get_staker_info_v1` response, an `Option<StakerInfoV1>`:
// https://github.com/starkware-libs/starknet-staking/blob/main/docs/spec.md#stakerinfov1
const (
	stakerInfoRewardAddressIndex = 1
	stakerInfoUnstakeTimeIndex   = 3
)

const (
	// Used to log FRI amounts in decimal
	decimalBase = 10
	// STRK has 18 decimals: 1 STRK = 1e18 FRI
	strkDecimals = 18
	// Decimals used when logging STRK amounts
	strkLoggedDecimals = 2
)

const (
	claimLogPrefix = "Auto-Claiming Rewards: "
	rewardAccount  = "reward"
	claimTimeout   = 30 * time.Second
	claimMaxBlocks = constants.MinAttestationWindow - 3

	claimTrackingTimeout = 2 * time.Minute
	claimStatusInterval  = 2 * time.Second
)

var (
	errFeeExceedsClaimMaxFee = errors.New("estimated fee is greater than claim max fee")
	errResponseTooShort      = errors.New("response is too short")
)

// RewardSigner is a signer that can claim rewards from the staking contract.
// It is used for the validator to claim rewards automatically, an optional feature
// that can be enabled by setting the corresponding flags in the config.
//
//go:generate go tool mockgen -destination=../../mocks/mock_reward_signer.go -package=mocks github.com/NethermindEth/starknet-staking-v2/validator/signer RewardSigner
type RewardSigner interface {
	Address() *types.Address
	ClaimRewards(ctx context.Context, tracer metrics.Tracer)
}

// rewardSigner is the implementation of the RewardSigner interface.
//
//go:generate go tool mockgen -destination=../../mocks/mock_rpc_provider.go -package=mocks github.com/NethermindEth/starknet.go/rpc RPCProvider
type rewardSigner struct {
	logger        log.Logger
	signer        Signer
	provider      rpc.RPCProvider
	stakerAddress *types.Address

	// Max fee, in FRI, to pay for the claim transaction
	claimMaxFee felt.Felt
	// Amount of unclaimed rewards, in STRK, that triggers a claim
	claimThreshold uint64
	claimTimeout   time.Duration
	claiming       atomic.Bool

	claimTrackingTimeout time.Duration
	claimStatusInterval  time.Duration
}

var _ RewardSigner = (*rewardSigner)(nil)

// The relevant fields of the staker info returned by the staking contract
type stakerInfo struct {
	rewardAddress    felt.Felt
	unclaimedRewards felt.Felt
	unstaking        bool
}

// The latest block when a claim starts, and the reward account nonce it is sent with
type claimStart struct {
	block uint64
	nonce *felt.Felt
}

// Creates a new RewardSigner and verifies that the configured reward account is allowed
// to claim the staker rewards, i.e. it's either the staker address or its reward address.
// When using an external signer, it also verifies that the signer is able to sign.
func NewRewardSigner(
	ctx context.Context,
	provider rpc.RPCProvider,
	logger log.Logger,
	rewardConfig *config.Reward,
	contractAddresses *config.ContractAddresses,
	stakerAddress *types.Address,
	isExternal bool,
) (RewardSigner, error) {
	signerConf := makeSignerConfFromRewardConf(rewardConfig)
	signerLogger := withAccountField(logger, rewardAccount)

	var signer Signer

	if isExternal {
		externalSigner, err := NewExternalSigner(
			ctx, provider, signerLogger, &signerConf, contractAddresses,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to create external signer: %w", err)
		}
		signer = &externalSigner
	} else {
		internalSigner, err := NewInternalSigner(
			ctx, provider, signerLogger, &signerConf, contractAddresses,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to create internal signer: %w", err)
		}
		signer = &internalSigner
	}

	rs := &rewardSigner{
		logger:         logger,
		signer:         signer,
		provider:       provider,
		stakerAddress:  stakerAddress,
		claimMaxFee:    felt.FromUint64[felt.Felt](rewardConfig.ClaimMaxFee),
		claimThreshold: rewardConfig.ClaimThreshold,
		claimTimeout:   claimTimeout,
		claiming:       atomic.Bool{},

		claimTrackingTimeout: claimTrackingTimeout,
		claimStatusInterval:  claimStatusInterval,
	}

	if err := rs.checkRewardAddress(ctx); err != nil {
		return nil, fmt.Errorf("reward address check: %w", err)
	}

	if isExternal {
		if err := rs.checkExternalSigner(ctx); err != nil {
			return nil, fmt.Errorf("external reward signer check: %w", err)
		}
	}

	return rs, nil
}

func withAccountField(logger log.Logger, accountName string) log.Logger {
	if zapLogger, ok := logger.(*log.ZapLogger); ok {
		return zapLogger.WithOptions(zap.Fields(zap.String("account", accountName)))
	}

	return logger
}

func makeSignerConfFromRewardConf(rewardConfig *config.Reward) config.Signer {
	return config.Signer{
		ExternalURL:        rewardConfig.ExternalURL,
		PrivKey:            rewardConfig.PrivKey,
		OperationalAddress: rewardConfig.Address,
	}
}

func (rs *rewardSigner) Address() *types.Address {
	return rs.signer.Address()
}

// Only the staker address or its reward address are allowed to claim the staker rewards
func (rs *rewardSigner) checkRewardAddress(ctx context.Context) error {
	info, err := rs.fetchStakerInfo(ctx, rpc.WithBlockTag(rpc.BlockTagLatest))
	if err != nil {
		return fmt.Errorf("failed to fetch staker info: %w", err)
	}

	address := rs.Address().Felt()
	if !address.Equal(rs.stakerAddress.Felt()) && !address.Equal(&info.rewardAddress) {
		return fmt.Errorf(
			"the configured reward account %s is neither the staker address %s "+
				"nor its reward address %s",
			address.String(),
			rs.stakerAddress,
			&info.rewardAddress,
		)
	}

	return nil
}

// Signs a claim transaction, without sending it, so an unreachable external signer
// is detected at startup instead of when the first claim is due
func (rs *rewardSigner) checkExternalSigner(ctx context.Context) error {
	nonce, err := rs.nonce(ctx)
	if err != nil {
		return fmt.Errorf("failed to get nonce: %w", err)
	}
	_, err = rs.buildClaimRewardTransaction(ctx, nonce)

	return err
}

// ClaimRewards claims rewards if the unclaimed rewards amount reaches the claim threshold.
// All errors and state changes are logged and recorded in the tracer, the feature does not
// stop the flow.
func (rs *rewardSigner) ClaimRewards(ctx context.Context, tracer metrics.Tracer) {
	if !rs.claiming.CompareAndSwap(false, true) {
		rs.logger.Warn(claimLogPrefix + "the previous claim is still running; skipping claim...")

		return
	}
	defer rs.claiming.Store(false)
	defer func() {
		if r := recover(); r != nil {
			rs.logger.Error(
				claimLogPrefix+"claim aborted by an unexpected error", zap.Any("error", r),
			)
			tracer.RecordRewardClaimFailure()
		}
	}()

	claimCtx, cancel := context.WithTimeout(ctx, rs.claimTimeout)
	defer cancel()

	if hash := rs.claimRewards(claimCtx, tracer); hash != nil {
		rs.trackClaim(ctx, hash, tracer)
	}
}

func (rs *rewardSigner) claimRewards(ctx context.Context, tracer metrics.Tracer) *felt.Felt {
	pref := claimLogPrefix
	rs.logger.Debug(pref + "starting claim rewards")

	info, err := rs.fetchStakerInfo(ctx, rpc.WithBlockTag(rpc.BlockTagLatest))
	if err != nil {
		rs.logger.Error(pref+"failed to get unclaimed rewards amount", zap.Error(err))
		tracer.RecordRewardClaimFailure()

		return nil
	}
	tracer.UpdateRewardUnclaimed(friToStrkFloor(&info.unclaimedRewards))

	// The contract returns the unclaimed rewards in FRI
	unclaimedRewardsStrk := friToStrkString(&info.unclaimedRewards)
	if utils.STRKToFRI(float64(rs.claimThreshold)).Cmp(&info.unclaimedRewards) > 0 {
		rs.logger.Info(
			pref+"unclaimed rewards amount is below claim threshold; skipping claim...",
			zap.String("unclaimedRewardsSTRK", unclaimedRewardsStrk),
			zap.String("unclaimedRewardsFRI", info.unclaimedRewards.Text(decimalBase)),
			zap.Uint64("claimThresholdSTRK", rs.claimThreshold),
		)

		return nil
	}

	rs.logger.Info(
		pref+"rewards amount reached claim threshold; claiming rewards...",
		zap.String("unclaimedRewardsSTRK", unclaimedRewardsStrk),
		zap.String("unclaimedRewardsFRI", info.unclaimedRewards.Text(decimalBase)),
	)

	start := rs.startClaim(ctx, tracer)
	if start == nil {
		return nil
	}

	return rs.sendClaim(ctx, tracer, start)
}

// Reads the latest block and the reward account nonce the claim is sent with. Returns
// nil if any of them can't be read
func (rs *rewardSigner) startClaim(ctx context.Context, tracer metrics.Tracer) *claimStart {
	block, err := rs.provider.BlockNumber(ctx)
	if err != nil {
		rs.logger.Error(claimLogPrefix+"failed to get the latest block number", zap.Error(err))
		tracer.RecordRewardClaimFailure()

		return nil
	}

	nonce, err := rs.nonce(ctx)
	if err != nil {
		rs.logger.Error(claimLogPrefix+"failed to get the reward account nonce", zap.Error(err))
		tracer.RecordRewardClaimFailure()

		return nil
	}

	return &claimStart{block: block, nonce: nonce}
}

func (rs *rewardSigner) nonce(ctx context.Context) (*felt.Felt, error) {
	return rs.provider.Nonce(ctx, rpc.WithBlockTag(rpc.BlockTagPreConfirmed), rs.Address().Felt())
}

func (rs *rewardSigner) sendClaim(
	ctx context.Context, tracer metrics.Tracer, start *claimStart,
) *felt.Felt {
	pref := claimLogPrefix
	startBlock := start.block

	txn, err := rs.buildClaimRewardTransaction(ctx, start.nonce)
	if err != nil {
		rs.logger.Error(pref+"failed to build claim reward transaction", zap.Error(err))
		tracer.RecordRewardClaimFailure()

		return nil
	}

	overallFee, err := rs.populateFees(ctx, &txn)
	if err != nil {
		if errors.Is(err, errFeeExceedsClaimMaxFee) {
			rs.logger.Warn(
				pref+"estimated fee exceeds claim max fee; skipping claim...",
				zap.String("overallFeeFRI", overallFee.Text(decimalBase)),
				zap.String("claimMaxFeeFRI", rs.claimMaxFee.Text(decimalBase)),
			)
			tracer.RecordRewardClaimMaxFeeExceeded()

			return nil
		}
		rs.logger.Error(pref+"failed to populate fees", zap.Error(err))
		tracer.RecordRewardClaimFailure()

		return nil
	}

	latestBlock, err := rs.provider.BlockNumber(ctx)
	if err != nil {
		rs.logger.Error(pref+"failed to get the latest block number", zap.Error(err))
		tracer.RecordRewardClaimFailure()

		return nil
	}
	if latestBlock > startBlock+claimMaxBlocks {
		rs.logger.Warn(
			pref+"claim not ready within the block limit; skipping claim so it can't take "+
				"the nonce of the next attestation...",
			zap.Uint64("startBlockNumber", startBlock),
			zap.Uint64("latestBlockNumber", latestBlock),
			zap.Uint64("blockLimit", claimMaxBlocks),
		)
		tracer.RecordRewardClaimFailure()

		return nil
	}

	resp, err := rs.provider.AddInvokeTransaction(ctx, &txn)
	if err != nil {
		rs.logger.Error(
			pref+"failed to send reward claim transaction",
			zap.Error(ReadableContractError(err)),
		)
		tracer.RecordRewardClaimFailure()

		return nil
	}
	tracer.RecordRewardClaimSubmitted()

	rs.logger.Info(
		pref+"reward claim transaction sent successfully",
		zap.String("transactionHash", resp.Hash.String()),
	)

	return resp.Hash
}

func (rs *rewardSigner) trackClaim(ctx context.Context, hash *felt.Felt, tracer metrics.Tracer) {
	trackCtx, cancel := context.WithTimeout(ctx, rs.claimTrackingTimeout)
	defer cancel()

	ticker := time.NewTicker(rs.claimStatusInterval)
	defer ticker.Stop()

	for {
		select {
		case <-trackCtx.Done():
			if ctx.Err() == nil {
				rs.logger.Warn(
					claimLogPrefix+"reward claim transaction not accepted on L2 in time; "+
						"check its status manually",
					zap.String("transactionHash", hash.String()),
					zap.Duration("waited", rs.claimTrackingTimeout),
				)
			}

			return
		case <-ticker.C:
		}

		status, err := rs.provider.TransactionStatus(trackCtx, hash)
		if err != nil {
			rs.logger.Debug(
				claimLogPrefix+"reward claim transaction status not available yet",
				zap.String("transactionHash", hash.String()),
				zap.Error(err),
			)

			continue
		}

		if status.ExecutionStatus == rpc.TxnExecutionStatusREVERTED {
			rs.logger.Error(
				claimLogPrefix+"reward claim transaction REVERTED",
				zap.String("transactionHash", hash.String()),
				zap.String("failureReason", status.FailureReason),
			)
			tracer.RecordRewardClaimFailure()

			return
		}

		accepted := status.FinalityStatus == rpc.TxnStatusAcceptedOnL2 ||
			status.FinalityStatus == rpc.TxnStatusAcceptedOnL1
		if accepted {
			rs.logger.Info(
				claimLogPrefix+"reward claim transaction accepted",
				zap.String("transactionHash", hash.String()),
				zap.String("finalityStatus", string(status.FinalityStatus)),
			)
			tracer.RecordRewardClaimConfirmed()
			rs.refreshUnclaimed(trackCtx, tracer)

			return
		}
	}
}

func (rs *rewardSigner) refreshUnclaimed(ctx context.Context, tracer metrics.Tracer) {
	info, err := rs.fetchStakerInfo(ctx, rpc.WithBlockTag(rpc.BlockTagLatest))
	if err != nil {
		rs.logger.Warn(
			claimLogPrefix+"failed to refresh the unclaimed rewards amount after the claim",
			zap.Error(err),
		)

		return
	}
	tracer.UpdateRewardUnclaimed(friToStrkFloor(&info.unclaimedRewards))
}

func (rs *rewardSigner) fetchStakerInfo(
	ctx context.Context, blockID rpc.BlockID,
) (stakerInfo, error) {
	functionCall := rpc.FunctionCall{
		ContractAddress:    rs.signer.ValidationContracts().Staking.Felt(),
		EntryPointSelector: utils.GetSelectorFromNameFelt(stakerInfoEntrypoint),
		Calldata:           []*felt.Felt{rs.stakerAddress.Felt()},
	}

	resp, err := rs.signer.Call(ctx, functionCall, blockID)
	if err != nil {
		return stakerInfo{}, contractCallError(stakingContractName, &functionCall, err)
	}

	result, err := rs.decodeGetStakerInfoV1(resp)
	if err != nil {
		return stakerInfo{}, fmt.Errorf("decoding 'get_staker_info_v1': %w", err)
	}

	return result, nil
}

// Decodes the `Option<StakerInfoV1>` returned by `get_staker_info_v1`.
// https://github.com/starkware-libs/starknet-staking/blob/main/docs/spec.md#stakerinfov1
func (rs *rewardSigner) decodeGetStakerInfoV1(resp []*felt.Felt) (stakerInfo, error) {
	if len(resp) == 0 {
		return stakerInfo{}, errors.New("response is empty")
	}

	isStaker, err := isOptionSome(resp[0])
	if err != nil {
		return stakerInfo{}, fmt.Errorf("staker info: %w", err)
	}
	if !isStaker {
		return stakerInfo{}, fmt.Errorf(
			"staker address %s not found by the staking contract",
			rs.stakerAddress,
		)
	}

	if len(resp) <= stakerInfoUnstakeTimeIndex {
		return stakerInfo{}, errResponseTooShort
	}

	isUnstaking, err := isOptionSome(resp[stakerInfoUnstakeTimeIndex])
	if err != nil {
		return stakerInfo{}, fmt.Errorf("unstake time: %w", err)
	}

	// `amount_own` follows `unstake_time`, which holds an extra felt (the timestamp
	// seconds) when it is `Some`. `unclaimed_rewards_own` follows `amount_own`.
	amountOwnIndex := stakerInfoUnstakeTimeIndex + 1
	if isUnstaking {
		amountOwnIndex++
	}
	unclaimedRewardsIndex := amountOwnIndex + 1
	if len(resp) <= unclaimedRewardsIndex {
		return stakerInfo{}, errResponseTooShort
	}

	return stakerInfo{
		rewardAddress:    *resp[stakerInfoRewardAddressIndex],
		unclaimedRewards: *resp[unclaimedRewardsIndex],
		unstaking:        isUnstaking,
	}, nil
}

// Formats an amount in FRI as STRK truncated to 2 decimals. It's truncated instead of
// rounded so a value below the threshold isn't logged as equal to it, e.g.
// 999999999999999999 FRI is logged as 0.99 STRK instead of 1
func friToStrkString(fri *felt.Felt) string {
	pow10 := func(exp int64) *big.Int {
		return new(big.Int).Exp(big.NewInt(decimalBase), big.NewInt(exp), nil)
	}
	truncated := new(big.Int).Quo(fri.BigInt(new(big.Int)), pow10(strkDecimals-strkLoggedDecimals))

	strk := new(big.Rat).SetFrac(truncated, pow10(strkLoggedDecimals))

	return strk.FloatString(strkLoggedDecimals)
}

func friToStrkFloor(fri *felt.Felt) float64 {
	strk := new(big.Rat).SetFrac(
		fri.BigInt(new(big.Int)),
		new(big.Int).Exp(big.NewInt(decimalBase), big.NewInt(strkDecimals), nil),
	)
	value, _ := strk.Float64()
	if new(big.Rat).SetFloat64(value).Cmp(strk) > 0 {
		value = math.Nextafter(value, 0)
	}

	return value
}

// Returns whether a serialised Cairo `Option` variant is `Some` (0) or `None` (1)
func isOptionSome(variant *felt.Felt) (bool, error) {
	switch {
	case variant.IsZero():
		return true, nil
	case variant.IsOne():
		return false, nil
	default:
		return false, fmt.Errorf("invalid Option variant %s", variant)
	}
}

// Builds and signs the claim transaction with the given nonce
func (rs *rewardSigner) buildClaimRewardTransaction(
	ctx context.Context, nonce *felt.Felt,
) (rpc.BroadcastInvokeTxnV3, error) {
	invokeCall := []rpc.InvokeFunctionCall{{
		ContractAddress: rs.signer.ValidationContracts().Staking.Felt(),
		FunctionName:    "claim_rewards",
		CallData:        []*felt.Felt{rs.stakerAddress.Felt()},
	}}
	call := utils.InvokeFuncCallsToFunctionCalls(invokeCall)
	calldata := account.FmtCallDataCairo2(call)
	defaultResources := makeDefaultResources()

	// Taken from starknet.go `utils.BuildInvokeTxn`. Claiming isn't time-sensitive,
	// so no tip is paid
	claimTransaction := rpc.BroadcastInvokeTxnV3{
		Type:                  rpc.TransactionTypeInvoke,
		SenderAddress:         rs.Address().Felt(),
		Calldata:              calldata,
		Version:               rpc.TransactionV3WithQueryBit,
		Signature:             []*felt.Felt{},
		Nonce:                 nonce,
		ResourceBounds:        &defaultResources,
		Tip:                   "0x0",
		PayMasterData:         []*felt.Felt{},
		AccountDeploymentData: []*felt.Felt{},
		NonceDataMode:         rpc.DAModeL1,
		FeeMode:               rpc.DAModeL1,
		Proof:                 []string{},
		ProofFacts:            []*felt.Felt{},
	}

	_, err := rs.signer.SignTransaction(ctx, &claimTransaction)
	if err != nil {
		return rpc.BroadcastInvokeTxnV3{}, fmt.Errorf("failed to sign transaction: %w", err)
	}

	return claimTransaction, nil
}

// populateFees estimates the fee and populates the transaction with the fee.
// Returns the estimated overall fee and an error.
// If the estimated fee exceeds the claim max fee, [errFeeExceedsClaimMaxFee] is returned
// alongside the estimated fee, and the transaction is left untouched.
func (rs *rewardSigner) populateFees(
	ctx context.Context, txn *rpc.BroadcastInvokeTxnV3,
) (felt.Felt, error) {
	estimate, err := rs.signer.EstimateFee(ctx, txn)
	if err != nil {
		return felt.Felt{}, fmt.Errorf("failed to estimate fee: %w", ReadableContractError(err))
	}
	overallFee := *estimate.OverallFee

	if rs.claimMaxFee.Cmp(&overallFee) < 0 {
		return overallFee, errFeeExceedsClaimMaxFee
	}

	txn.ResourceBounds = utils.FeeEstToResBoundsMap(estimate, constants.FeeEstimationMultiplier)

	// patch for making sure txn.Version is correct
	txn.Version = rpc.TransactionV3

	_, err = rs.signer.SignTransaction(ctx, txn)
	if err != nil {
		return overallFee, fmt.Errorf("failed to sign the transaction: %w", err)
	}

	return overallFee, nil
}
