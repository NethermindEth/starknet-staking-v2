package main_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NethermindEth/juno/core/felt"
	main "github.com/NethermindEth/starknet-staking-v2/cmd/validator"
	"github.com/NethermindEth/starknet-staking-v2/validator"
	snGoUtils "github.com/NethermindEth/starknet.go/utils"
	"github.com/stretchr/testify/require"
)

const (
	epochInfoEntryPoint  = "get_attestation_info_by_operational_address"
	stakerInfoEntryPoint = "get_staker_info_v1"
	supportedSpecVersion = "0.10.2"
	startupRetryDelay    = 3 * time.Second
	startupRetryLog      = "cannot start validator. Retrying in 3s"
	syncPollDelay        = 10 * time.Second
	// What a `nodeFault` gets as the method of a feeder gateway request
	feederRequest   = "feeder get_block"
	syncCheckFlag   = "--sync-check"
	syncCheckEnvVar = "VALIDATOR_SYNC_CHECK"
	// Logged when the sync check starts
	syncCheckingLog = "checking that the node is synced with the chain head"
)

var startupRetries atomic.Int64

func TestMain(m *testing.M) {
	// No test may reach a real feeder gateway. Tests set a local one with `UseFeeder`,
	// and the sync check is only enabled by the tests that say so
	validator.NoFeeders()
	if err := os.Unsetenv(syncCheckEnvVar); err != nil {
		panic(err)
	}
	if os.Getenv(runMainEnvVar) != "" {
		validator.Sleep = func(time.Duration) {}
		command := main.NewCommand()
		command.SetArgs(os.Args[1:])
		if err := command.ExecuteContext(context.Background()); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	validator.Sleep = func(delay time.Duration) {
		if delay == startupRetryDelay {
			startupRetries.Add(1)

			return
		}
		if delay == syncPollDelay {
			return
		}
		time.Sleep(delay)
	}
	os.Exit(m.Run())
}

type nodeFault func(method, entryPoint string) (status int, body string, ok bool)

func newFaultyNode(
	t *testing.T, specVersion string, fault nodeFault,
) (ctx context.Context, httpURL, wsURL string) {
	t.Helper()

	var cancel context.CancelFunc
	ctx, cancel = context.WithCancel(t.Context())
	t.Cleanup(cancel)

	backend := validator.MockRPCServer(t, validator.MockRPC{
		Results: map[string]string{"starknet_specVersion": `"` + specVersion + `"`},
		CallResults: map[string]string{
			epochInfoEntryPoint:  `["0x789", "0x1", "0xa", "0x1", "0x1"]`,
			stakerInfoEntryPoint: `["0x0", "0x789", "0x456", "0x1", "0x0", "0x0"]`,
		},
		OnWSUpgrade: cancel,
	})
	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(backendURL)

	selectorNames := map[felt.Felt]string{}
	for _, name := range []string{epochInfoEntryPoint, stakerInfoEntryPoint} {
		selectorNames[*snGoUtils.GetSelectorFromNameFelt(name)] = name
	}

	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			w.WriteHeader(http.StatusBadRequest)

			return
		}
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.Unmarshal(body, &req)
		if r.Method == http.MethodGet {
			req.Method = feederRequest
		}
		var entryPoint string
		if req.Method == "starknet_call" && len(req.Params) > 0 {
			var call struct {
				Selector felt.Felt `json:"entry_point_selector"`
			}
			if json.Unmarshal(req.Params[0], &call) == nil {
				entryPoint = selectorNames[call.Selector]
			}
		}

		if status, faultBody, ok := fault(req.Method, entryPoint); ok {
			if status == dropConnection {
				hijackAndClose(w)

				return
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(faultBody))

			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	validator.UseFeeder(t, front.URL)

	return ctx, front.URL, "ws" + strings.TrimPrefix(backend.URL, "http")
}

func failFirst(times int, method, entryPoint string, status int, body string) nodeFault {
	var mu sync.Mutex
	hits := 0

	return func(reqMethod, reqEntryPoint string) (int, string, bool) {
		mu.Lock()
		defer mu.Unlock()

		otherRequest := reqMethod != method || (entryPoint != "" && reqEntryPoint != entryPoint)
		if otherRequest || hits >= times {
			return 0, "", false
		}
		hits++

		return status, body, true
	}
}

const dropConnection = -1

func hijackAndClose(w http.ResponseWriter) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return
	}
	conn, _, err := hijacker.Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

func noFault(string, string) (status int, body string, ok bool) { return 0, "", false }

const internalErrorBody = `{"jsonrpc": "2.0", "id": 1, ` +
	`"error": {"code": -32603, "message": "Internal error"}}`

func validatorArgs(httpURL, wsURL, rewardAddress string, extraArgs ...string) []string {
	args := []string{
		"--provider-http", httpURL,
		"--provider-ws", wsURL,
		"--signer-op-address", "0x456",
		"--signer-priv-key", "0x123",
	}
	if rewardAddress != "" {
		args = append(args,
			"--reward-address", rewardAddress,
			"--reward-priv-key", "0xabc",
			"--reward-claim-threshold", "1",
		)
	}

	return append(args, extraArgs...)
}

func runValidator(
	t *testing.T, ctx context.Context, args []string,
) (retries int, logs string, err error) {
	t.Helper()

	logFile, err := os.CreateTemp(t.TempDir(), "validator-*.log")
	require.NoError(t, err)
	stderr := os.Stderr
	os.Stderr = logFile
	startupRetries.Store(0)

	command := main.NewCommand()
	command.SetArgs(args)
	runErr := command.ExecuteContext(ctx)

	os.Stderr = stderr
	retries = int(startupRetries.Load())
	output, err := os.ReadFile(logFile.Name())
	require.NoError(t, err)
	require.NoError(t, logFile.Close())

	return retries, string(output), runErr
}

func TestStartupRetries(t *testing.T) {
	t.Run("Unreachable provider is retried up to max retries", func(t *testing.T) {
		closed := httptest.NewServer(http.NotFoundHandler())
		closed.Close()

		retries, logs, err := runValidator(t, t.Context(), validatorArgs(
			closed.URL, "ws://localhost:1", "", "--max-retries", "2",
		))

		require.ErrorContains(t, err, "cannot start validator, no retries left (--max-retries 2)")
		require.ErrorContains(t, err, "cannot reach RPC provider at "+closed.URL+
			": connection refused")
		require.Equal(t, 2, retries)
		require.Equal(t, 2, strings.Count(logs, startupRetryLog))
		require.Contains(t, logs, `"retriesLeft": "2"`)
		require.Contains(t, logs, `"retriesLeft": "1"`)
	})

	t.Run("Provider failing temporarily", func(t *testing.T) {
		testCases := []struct {
			name      string
			fault     nodeFault
			extraArgs []string
			// Start of the error each retry logs (any error when empty), and whether the
			// sync check ran after the last one
			retriedErr string
			checked    bool
		}{
			{
				name: "HTTP 503",
				fault: failFirst(
					2, "starknet_specVersion", "", http.StatusServiceUnavailable, "starting",
				),
			},
			{
				name: "chain id request",
				fault: failFirst(
					2, "starknet_chainId", "", http.StatusBadGateway, "bad gateway",
				),
			},
			{
				name: "chain id request of the sync check",
				fault: failFirst(
					2, "starknet_chainId", "", http.StatusBadGateway, "bad gateway",
				),
				extraArgs:  []string{syncCheckFlag},
				retriedErr: "failed to fetch the chain id: ",
				checked:    true,
			},
			{
				name: "latest block request of the sync check",
				fault: failFirst(
					2, "starknet_blockHashAndNumber", "", http.StatusServiceUnavailable,
					"unavailable",
				),
				extraArgs:  []string{syncCheckFlag},
				retriedErr: "waiting for node to sync: ",
				checked:    true,
			},
		}
		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				ctx, httpURL, wsURL := newFaultyNode(t, supportedSpecVersion, tc.fault)

				retries, logs, err := runValidator(
					t, ctx, validatorArgs(httpURL, wsURL, "", tc.extraArgs...),
				)

				require.NoError(t, err)
				require.Equal(t, 2, retries)
				require.Equal(t, 2, strings.Count(logs, startupRetryLog))
				require.Equal(
					t, 2, strings.Count(logs, startupRetryLog+"\t"+`{"error": "`+tc.retriedErr),
				)
				checkedAt := strings.LastIndex(logs, syncCheckingLog)
				if tc.checked {
					require.Greater(t, checkedAt, strings.LastIndex(logs, startupRetryLog))
				} else {
					require.Equal(t, -1, checkedAt)
				}
			})
		}
	})

	t.Run("Starts without the sync check by default", func(t *testing.T) {
		var syncRequests atomic.Int64
		ctx, httpURL, wsURL := newFaultyNode(
			t, supportedSpecVersion, func(method, _ string) (int, string, bool) {
				if method == feederRequest || method == "starknet_blockHashAndNumber" {
					syncRequests.Add(1)
				}

				return 0, "", false
			},
		)

		retries, logs, err := runValidator(t, ctx, validatorArgs(httpURL, wsURL, ""))

		require.NoError(t, err)
		require.Equal(t, 0, retries)
		require.NotContains(t, logs, "synced")
		require.Contains(t, logs, "using internal signer")
		require.Zero(t, syncRequests.Load())
	})

	t.Run("Sync check waits for a node behind the chain head", func(t *testing.T) {
		const behindBody = `{"jsonrpc": "2.0", "id": 1, "result": ` +
			`{"block_hash": "0x2", "block_number": 10}}`
		ctx, httpURL, wsURL := newFaultyNode(t, supportedSpecVersion, failFirst(
			2, "starknet_blockHashAndNumber", "", http.StatusOK, behindBody,
		))

		retries, logs, err := runValidator(
			t, ctx, validatorArgs(httpURL, wsURL, "", syncCheckFlag),
		)

		require.NoError(t, err)
		require.Equal(t, 0, retries)
		require.Contains(t, logs, "node is not synced. Waiting for it to sync before starting")
		require.Contains(t, logs, `"currentBlock": 10, "highestBlock": 100, "blocksBehind": 90`)
		syncedAt := strings.Index(logs, "node is synced")
		require.GreaterOrEqual(t, syncedAt, 0)
		require.Less(t, syncedAt, strings.Index(logs, "using internal signer"))
	})

	t.Run("Sync check waits for a feeder gateway that fails", func(t *testing.T) {
		// A chain head request is tried 3 times, so this fails the first one
		ctx, httpURL, wsURL := newFaultyNode(t, supportedSpecVersion, failFirst(
			3, feederRequest, "", http.StatusServiceUnavailable, "unavailable",
		))

		retries, logs, err := runValidator(
			t, ctx, validatorArgs(httpURL, wsURL, "", syncCheckFlag),
		)

		require.NoError(t, err)
		require.Equal(t, 0, retries)
		const noHeadLine = "cannot read the chain head, which the sync check (--sync-check) " +
			"needs. Waiting for the feeder gateway to answer before starting\t" +
			`{"error": "feeder gateway request failed: 503 Service Unavailable"}`
		require.Equal(t, 1, strings.Count(logs, noHeadLine))
		// Logged before the check, so a feeder gateway slow to fail is not a silent wait
		checkingAt := strings.Index(logs, syncCheckingLog)
		require.GreaterOrEqual(t, checkingAt, 0)
		require.Less(t, checkingAt, strings.Index(logs, noHeadLine))
		syncedAt := strings.Index(logs, "node is synced\n")
		require.Greater(t, syncedAt, strings.Index(logs, noHeadLine))
		require.Less(t, syncedAt, strings.Index(logs, "using internal signer"))
	})

	t.Run("Sync check fails on a chain with no known feeder", func(t *testing.T) {
		const customChainBody = `{"jsonrpc": "2.0", "id": 1, "result": "0x534e5f435553544f4d"}`
		var feederRequests atomic.Int64
		chainID := failFirst(math.MaxInt, "starknet_chainId", "", http.StatusOK, customChainBody)
		ctx, httpURL, wsURL := newFaultyNode(
			t, supportedSpecVersion, func(method, entryPoint string) (int, string, bool) {
				if method == feederRequest {
					feederRequests.Add(1)
				}

				return chainID(method, entryPoint)
			},
		)

		retries, logs, err := runValidator(
			t, ctx, validatorArgs(httpURL, wsURL, "", syncCheckFlag),
		)

		require.ErrorContains(
			t, err, `cannot start validator: the sync check is not available for chain id `+
				`"SN_CUSTOM" (the feeder gateway is known only for SN_SEPOLIA): `+
				"disable --sync-check",
		)
		require.Equal(t, 0, retries)
		require.NotContains(t, logs, syncCheckingLog)
		require.NotContains(t, logs, "using internal signer")
		require.Zero(t, feederRequests.Load())
	})

	t.Run("Sync check set through the config sources", func(t *testing.T) {
		const enabled = "true"
		testCases := []struct {
			name       string
			flag       string
			envVar     string
			configFile string
			checked    bool
		}{
			{name: "flag", flag: syncCheckFlag, checked: true},
			{name: "env var", envVar: enabled, checked: true},
			{name: "config file", configFile: `{"syncCheck": true}`, checked: true},
			{name: "flag over env var", flag: "--sync-check=false", envVar: enabled},
			{name: "env var over config file", envVar: "false", configFile: `{"syncCheck": true}`},
		}
		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				ctx, httpURL, wsURL := newFaultyNode(t, supportedSpecVersion, noFault)
				var extraArgs []string
				if tc.flag != "" {
					extraArgs = append(extraArgs, tc.flag)
				}
				// An empty env var is the same as an unset one
				t.Setenv(syncCheckEnvVar, tc.envVar)
				if tc.configFile != "" {
					configPath := filepath.Join(t.TempDir(), "config.json")
					require.NoError(t, os.WriteFile(configPath, []byte(tc.configFile), 0o600))
					extraArgs = append(extraArgs, "--config", configPath)
				}

				_, logs, err := runValidator(
					t, ctx, validatorArgs(httpURL, wsURL, "", extraArgs...),
				)

				require.NoError(t, err)
				require.Equal(t, tc.checked, strings.Contains(logs, syncCheckingLog))
				require.Contains(t, logs, "using internal signer")
			})
		}
	})

	t.Run("Reward startup calls failing temporarily", func(t *testing.T) {
		for _, entryPoint := range []string{epochInfoEntryPoint, stakerInfoEntryPoint} {
			t.Run(entryPoint, func(t *testing.T) {
				ctx, httpURL, wsURL := newFaultyNode(t, supportedSpecVersion, failFirst(
					1, "starknet_call", entryPoint, http.StatusOK, internalErrorBody,
				))

				retries, logs, err := runValidator(t, ctx, validatorArgs(
					httpURL, wsURL, "0x789", "--max-retries", "5",
				))

				require.NoError(t, err)
				require.Equal(t, 1, retries)
				require.Equal(t, 1, strings.Count(logs, startupRetryLog))
			})
		}
	})

	t.Run("Provider URL credentials stay out of the logs", func(t *testing.T) {
		const apiKey = "0123456789abcdef0123456789abcdef"
		ctx, httpURL, wsURL := newFaultyNode(t, supportedSpecVersion, failFirst(
			1, "starknet_chainId", "", dropConnection, "",
		))

		retries, logs, err := runValidator(t, ctx, validatorArgs(
			httpURL+"/v3/"+apiKey+"?apikey=topsecret", wsURL, "", "--log-level", "debug",
		))

		require.NoError(t, err)
		require.Equal(t, 1, retries)
		require.Contains(t, logs, startupRetryLog)
		require.Contains(t, logs, "/v3/REDACTED?apikey=REDACTED")
		require.NotContains(t, logs, apiKey)
		require.NotContains(t, logs, "topsecret")
	})

	t.Run("Errors that are not transient are not retried", func(t *testing.T) {
		contractErrorBody := `{"jsonrpc": "2.0", "id": 1, ` +
			`"error": {"code": 40, "message": "Contract error", ` +
			`"data": {"revert_error": "Staker does not exist"}}}`
		feltRevertBody := `{"jsonrpc": "2.0", "id": 1, ` +
			`"error": {"code": 40, "message": "Contract error", "data": {"revert_error": ` +
			`"0x46a6158a16a947e5916b2a2ca68501a45e93d7110e81aa2d6438b1c57c879a3, 0x0, ` +
			`0x5374616b657220646f6573206e6f74206578697374, 0x15"}}}`

		testCases := []struct {
			name          string
			specVersion   string
			fault         nodeFault
			rewardAddress string
			expectedErr   string
		}{
			{
				name:        "unsupported spec version",
				specVersion: "0.9.0",
				fault:       noFault,
				expectedErr: " uses RPC v0.9, but the validator needs RPC v0.10. To fix it, " +
					"add /rpc/v0_10 to the end of both provider URLs (HTTP and WS), " +
					"for example http://127.0.0.1:",
			},
			{
				name:        "wrong URL path",
				specVersion: supportedSpecVersion,
				fault: failFirst(
					1, "starknet_specVersion", "", http.StatusNotFound, "404 page not found",
				),
				expectedErr: "HTTP 404 Not Found",
			},
			{
				name:        "contract error",
				specVersion: supportedSpecVersion,
				fault: failFirst(
					1, "starknet_call", epochInfoEntryPoint,
					http.StatusOK, contractErrorBody,
				),
				rewardAddress: "0x789",
				expectedErr:   "Staker does not exist",
			},
			{
				name:        "contract revert encoded as felts",
				specVersion: supportedSpecVersion,
				fault: failFirst(
					1, "starknet_call", epochInfoEntryPoint, http.StatusOK, feltRevertBody,
				),
				rewardAddress: "0x789",
				expectedErr: "failed to fetch staking address from epoch info: calling " +
					"get_attestation_info_by_operational_address on the staking contract " +
					"0x3745ab04a431fc02871a139be6b93d9260b0ff3e779ad9c8b377183b23109f1 " +
					"failed: Staker does not exist; the operational address 0x456 is not " +
					"registered as a staker on SN_SEPOLIA (check --signer-op-address and " +
					"--staking-contract-address)",
			},
			{
				name:          "wrong reward address",
				specVersion:   supportedSpecVersion,
				fault:         noFault,
				rewardAddress: "0x999",
				expectedErr:   "reward address check",
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				ctx, httpURL, wsURL := newFaultyNode(t, tc.specVersion, tc.fault)

				retries, logs, err := runValidator(
					t, ctx, validatorArgs(httpURL, wsURL, tc.rewardAddress),
				)

				require.ErrorContains(t, err, tc.expectedErr)
				require.True(t, strings.HasPrefix(err.Error(), "cannot start validator: "))
				require.Equal(t, 0, retries)
				require.NotContains(t, logs, startupRetryLog)
			})
		}
	})
}
