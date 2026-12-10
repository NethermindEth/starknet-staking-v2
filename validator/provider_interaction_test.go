package validator_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/starknet"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/NethermindEth/starknet-staking-v2/mocks"
	"github.com/NethermindEth/starknet-staking-v2/validator"
	"github.com/NethermindEth/starknet-staking-v2/validator/config"
	"github.com/NethermindEth/starknet.go/client/rpcerr"
	"github.com/NethermindEth/starknet.go/rpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// The request of the sync check to the node
const latestBlockMethod = "starknet_blockHashAndNumber"

// A context that ends long after a request of the test is expected to time out, so the
// test fails instead of hanging when the request is never given up
func hangGuard(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)

	return ctx
}

func mockNodeWithSpecVersion(t *testing.T, specVersion string) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, err := w.Write(
				[]byte(`{"jsonrpc": "2.0", "result": "` + specVersion + `", "id": 1}`),
			)
			require.NoError(t, err)
		}),
	)
	t.Cleanup(server.Close)

	return server
}

func mockNodeWithStatus(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, err := w.Write([]byte(body))
			require.NoError(t, err)
		}),
	)
	t.Cleanup(server.Close)

	return server
}

func notTLSServer(t *testing.T) string {
	t.Helper()

	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			_, _ = conn.Write([]byte("not a TLS server\n"))
			_ = conn.Close()
		}
	}()

	return listener.Addr().String()
}

func mockNodeWithBody(t *testing.T, body string) *httptest.Server {
	t.Helper()

	return mockNodeWithStatus(t, http.StatusOK, body)
}

func TestNewProvider(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	logger := log.NewNopZapLogger()

	t.Run("Error creating provider", func(t *testing.T) {
		providerURL := "wrong url"

		provider, err := validator.NewProvider(t.Context(), providerURL, logger)

		require.Nil(t, provider)
		expectedErrorMsg := "cannot create RPC provider at " + providerURL
		require.ErrorContains(t, err, expectedErrorMsg)
	})

	t.Run("Supported spec version", func(t *testing.T) {
		for _, specVersion := range []string{
			"0.10.2", "0.10.3", "v0.10.3", "0.10.4",
			"0.10.2+juno", "0.10.3+juno", "v0.10.4+build.1",
			"0.10.3-rc.0", "0.10.3-rc1", "0.10.2-rc1", "v0.10.4-rc.2+build.1",
		} {
			t.Run(specVersion, func(t *testing.T) {
				server := mockNodeWithSpecVersion(t, specVersion)

				provider, err := validator.NewProvider(t.Context(), server.URL, logger)

				require.NoError(t, err)
				require.NotNil(t, provider)
			})
		}
	})

	t.Run("Node serving another RPC version", func(t *testing.T) {
		const (
			v09SpecVersion = "0.9.0"
			needsV010      = " uses RPC v0.9, but the validator needs RPC v0.10. To fix it, "
			addRPCPath     = "add /rpc/v0_10 to the end of both provider URLs (HTTP and WS), "
			changeV09      = "change v0_9 to v0_10 in both provider URLs (HTTP and WS), "
			genericFix     = "point both provider URLs (HTTP and WS) at the node's RPC v0.10 endpoint"
		)
		apiKey := strings.Repeat("a1", 16)
		testCases := []struct {
			name        string
			specVersion string
			path        string
			expectedErr string
		}{
			{
				name:        "v0.9 at the root path",
				specVersion: v09SpecVersion,
				expectedErr: "the node at %[1]s" + needsV010 + addRPCPath + "for example %[1]s/rpc/v0_10",
			},
			{
				name:        "v0.9 at the root path with a trailing slash",
				specVersion: v09SpecVersion,
				path:        "/",
				expectedErr: "the node at %[1]s/" + needsV010 + addRPCPath +
					"for example %[1]s/rpc/v0_10",
			},
			{
				name:        "v0.9 at the root path with an API key in the query",
				specVersion: v09SpecVersion,
				path:        "?apikey=" + apiKey,
				expectedErr: "the node at %[1]s?apikey=REDACTED" + needsV010 + addRPCPath +
					"for example %[1]s/rpc/v0_10?apikey=REDACTED",
			},
			{
				name:        "v0.9 at the v0_9 path",
				specVersion: v09SpecVersion,
				path:        "/rpc/v0_9",
				expectedErr: "the node at %[1]s/rpc/v0_9" + needsV010 + changeV09 +
					"for example %[1]s/rpc/v0_10",
			},
			{
				name:        "v0.9 at a path holding an API key",
				specVersion: v09SpecVersion,
				path:        "/v0_9/" + apiKey,
				expectedErr: "the node at %[1]s/v0_9/REDACTED" + needsV010 + changeV09 +
					"for example %[1]s/v0_10/REDACTED",
			},
			{
				name:        "v0.9 at a path holding another RPC version first",
				specVersion: v09SpecVersion,
				path:        "/v0_8/rpc/v0_9",
				expectedErr: "the node at %[1]s/v0_8/rpc/v0_9" + needsV010 + changeV09 +
					"for example %[1]s/v0_8/rpc/v0_10",
			},
			{
				name:        "v0.9 at a path without an RPC version",
				specVersion: v09SpecVersion,
				path:        "/v3/" + apiKey,
				expectedErr: "the node at %[1]s/v3/REDACTED" + needsV010 + genericFix,
			},
			{
				name:        "v0.8 at the v0_8 path",
				specVersion: "0.8.1",
				path:        "/v0_8",
				expectedErr: "the node at %[1]s/v0_8 uses RPC v0.8, but the validator needs " +
					"RPC v0.10. To fix it, change v0_8 to v0_10 in both provider URLs " +
					"(HTTP and WS), for example %[1]s/v0_10",
			},
			{
				name:        "v0.11 pre-release at the v0_11 path",
				specVersion: "0.11.0-rc.0",
				path:        "/rpc/v0_11",
				expectedErr: "the node at %[1]s/rpc/v0_11 uses RPC v0.11, but the validator " +
					"needs RPC v0.10. To fix it, change v0_11 to v0_10 in both provider URLs " +
					"(HTTP and WS), for example %[1]s/rpc/v0_10",
			},
			{
				name:        "v1.10 at the v0_10 path",
				specVersion: "1.10.3",
				path:        "/rpc/v0_10",
				expectedErr: "the node at %[1]s/rpc/v0_10 uses RPC v1.10, but the validator " +
					"needs RPC v0.10. To fix it, " + genericFix,
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				server := mockNodeWithSpecVersion(t, tc.specVersion)

				provider, err := validator.NewProvider(t.Context(), server.URL+tc.path, logger)

				require.Nil(t, provider)
				require.EqualError(t, err, fmt.Sprintf(tc.expectedErr, server.URL))
				require.NotContains(t, err.Error(), apiKey)
				require.NotErrorIs(t, err, validator.ErrTransient)
			})
		}
	})

	t.Run("Node serving an unsupported RPC v0.10 release", func(t *testing.T) {
		for _, specVersion := range []string{"0.10.1", "0.10.5", "0.10.5-rc.0", "v0.10.1-rc.1"} {
			t.Run(specVersion, func(t *testing.T) {
				server := mockNodeWithSpecVersion(t, specVersion)

				provider, err := validator.NewProvider(t.Context(), server.URL, logger)

				require.Nil(t, provider)
				require.EqualError(t, err, fmt.Sprintf(
					"the node at %s uses RPC v%s, which the validator does not support. "+
						"To fix it, update the node and the validator to their latest releases",
					server.URL, strings.TrimPrefix(specVersion, "v"),
				))
				require.NotErrorIs(t, err, validator.ErrTransient)
			})
		}
	})

	t.Run("Node reporting a malformed RPC version", func(t *testing.T) {
		for _, specVersion := range []string{
			"0.10.3-", "0.10.3-rc.01", "0.10.03", "0.10", "V0.10.3", " 0.10.3", "garbage", "",
		} {
			t.Run(specVersion, func(t *testing.T) {
				server := mockNodeWithSpecVersion(t, specVersion)

				provider, err := validator.NewProvider(t.Context(), server.URL, logger)

				require.Nil(t, provider)
				require.EqualError(t, err, fmt.Sprintf(
					"the node at %s reports an RPC version the validator cannot read (%q). "+
						"The validator needs RPC v0.10",
					server.URL, specVersion,
				))
				require.NotErrorIs(t, err, validator.ErrTransient)
			})
		}
	})

	t.Run("Transport failures", func(t *testing.T) {
		closedServer := httptest.NewServer(http.NotFoundHandler())
		closedServer.Close()
		plainServer := mockNodeWithSpecVersion(t, "0.10.3")
		tlsServer := httptest.NewTLSServer(http.NotFoundHandler())
		t.Cleanup(tlsServer.Close)
		notTLSAddress := notTLSServer(t)

		testCases := []struct {
			name        string
			url         string
			expectedErr string
			transient   bool
		}{
			{
				name:        "connection refused",
				url:         closedServer.URL,
				expectedErr: "cannot reach RPC provider at " + closedServer.URL + ": connection refused",
				transient:   true,
			},
			{
				name: "HTTP 404",
				url:  mockNodeWithStatus(t, http.StatusNotFound, "404 page not found").URL,
				expectedErr: "cannot reach RPC provider at %s: HTTP 404 Not Found " +
					"(check the URL path)",
			},
			{
				name:        "HTTP 503",
				url:         mockNodeWithStatus(t, http.StatusServiceUnavailable, "").URL,
				expectedErr: "cannot reach RPC provider at %s: HTTP 503 Service Unavailable",
				transient:   true,
			},
			{
				name: "JSON-RPC internal error",
				url: mockNodeWithBody(
					t, `{"jsonrpc": "2.0", "error": {"code": -32603, "message": "busy"}, "id": 1}`,
				).URL,
				expectedErr: "answered the spec version request with error -32603: busy",
				transient:   true,
			},
			{
				name: "JSON-RPC method not found",
				url: mockNodeWithBody(
					t, `{"jsonrpc": "2.0", "error": {"code": -32601, "message": "nope"}, "id": 1}`,
				).URL,
				expectedErr: "answered the spec version request with error -32601: nope",
			},
			{
				name:        "TLS to a plain HTTP server",
				url:         "https" + strings.TrimPrefix(plainServer.URL, "http"),
				expectedErr: "server gave HTTP response to HTTPS client",
			},
			{
				name:        "TLS to a server that does not speak TLS",
				url:         "https://" + notTLSAddress,
				expectedErr: "first record does not look like a TLS handshake",
			},
			{
				name:        "untrusted certificate",
				url:         tlsServer.URL,
				expectedErr: "certificate signed by unknown authority",
			},
			{
				name: "API key in the URL",
				url:  closedServer.URL + "/v3/0123456789abcdef0123456789abcdef?apikey=secret",
				expectedErr: "cannot reach RPC provider at " + closedServer.URL +
					"/v3/REDACTED?apikey=REDACTED: connection refused",
				transient: true,
			},
			{
				name:        "invalid URL",
				url:         "http://127.0.0.1:port",
				expectedErr: "invalid RPC provider URL",
			},
			{
				name:        "unknown URL scheme",
				url:         "ftp://localhost:6060",
				expectedErr: "cannot create RPC provider at ftp://localhost:6060",
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				provider, err := validator.NewProvider(t.Context(), tc.url, logger)

				require.Nil(t, provider)
				expectedErr := tc.expectedErr
				if strings.Contains(expectedErr, "%s") {
					expectedErr = fmt.Sprintf(expectedErr, tc.url)
				}
				require.ErrorContains(t, err, expectedErr)
				require.NotContains(t, err.Error(), "-32603 Internal Error")
				if tc.transient {
					require.ErrorIs(t, err, validator.ErrTransient)
				} else {
					require.NotErrorIs(t, err, validator.ErrTransient)
				}
			})
		}
	})

	envVars, err := validator.LoadEnv(t)
	loadedEnvVars := err == nil
	if loadedEnvVars {
		t.Run("Successful provider creation", func(t *testing.T) {
			if err != nil {
				t.Skip(err)
			}

			provider, inErr := validator.NewProvider(t.Context(), envVars.HTTPProviderURL, logger)

			require.NoError(t, inErr)
			require.NotNil(t, provider)
		})
	} else {
		t.Logf("Ignoring tests that require env variables: %s", err)
	}
}

func TestBlockHeaderSubscription(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	logger := log.NewNopZapLogger()

	t.Run("Error creating provider", func(t *testing.T) {
		wsProviderURL := "wrong url"
		wsProvider, headerFeed, clientSubscription, err := validator.SubscribeToBlockHeaders(
			t.Context(), wsProviderURL, logger,
		)

		require.Nil(t, wsProvider)
		require.Nil(t, headerFeed)
		require.Nil(t, clientSubscription)
		expectedErrorMsg := "dialling WS provider at " + wsProviderURL
		require.ErrorContains(t, err, expectedErrorMsg)
	})

	// Cannot test error when subscribing to new block headers

	envVars, err := validator.LoadEnv(t)
	if loadedEnvVars := err == nil; loadedEnvVars {
		t.Run("Successfully subscribing to new block headers", func(t *testing.T) {
			wsProvider, headerChannel, clientSubscription, inErr := validator.SubscribeToBlockHeaders(
				t.Context(),
				envVars.WSProviderURL,
				logger,
			)

			require.NotNil(t, wsProvider)
			require.NotNil(t, headerChannel)
			require.NotNil(t, clientSubscription)
			require.Nil(t, inErr)

			wsProvider.Close()
			close(headerChannel)
		})
	} else {
		t.Logf("Ignoring tests that require env variables: %s", err)
	}
}

func TestNewRejectsNonWebsocketURL(t *testing.T) {
	for _, wsURL := range []string{"http://localhost:6061", "https://localhost:6061", "localhost"} {
		t.Run(wsURL, func(t *testing.T) {
			conf := config.Config{Provider: config.Provider{HTTP: "http://localhost:1", WS: wsURL}}

			_, err := validator.New(
				t.Context(), &conf, new(config.StarknetConfig), log.NewNopZapLogger(),
			)

			require.ErrorContains(t, err, "WS provider URL must use ws:// or wss://")
			require.NotErrorIs(t, err, validator.ErrTransient)
		})
	}
}

func TestNewStartupLogs(t *testing.T) {
	server := validator.MockRPCServer(t, validator.MockRPC{
		Results: nil,
		CallResults: map[string]string{
			"get_attestation_info_by_operational_address": `["0x789", "0x1", "0xa", "0x1", "0x1"]`,
			"get_staker_info_v1":                          `["0x0", "0x789", "0x456", "0x1", "0x0", "0x0"]`,
		},
		OnWSUpgrade: nil,
	})

	testCases := []struct {
		name         string
		signer       config.Signer
		expectedLine string
	}{
		{
			name:         "internal signer",
			signer:       config.Signer{OperationalAddress: "0x456", PrivKey: "0x123"},
			expectedLine: "using internal signer\n",
		},
		{
			name: "external signer",
			signer: config.Signer{
				OperationalAddress: "0x456", ExternalURL: "http://localhost:1",
			},
			expectedLine: `using external signer	{"externalSignerURL": "http://localhost:1"}`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			logger, err := log.NewZapLogger(
				log.NewLevel(log.INFO), log.WithWriter(&buf), log.WithColour(false),
			)
			require.NoError(t, err)
			conf := config.Config{
				Provider: config.Provider{HTTP: server.URL, WS: "ws://localhost:1"},
				Signer:   tc.signer,
				Reward: config.Reward{
					Address: "0x789", PrivKey: "0xabc", ClaimThreshold: 1,
				},
			}

			_, err = validator.New(
				t.Context(), &conf, new(config.StarknetConfig), logger,
			)

			require.NoError(t, err)
			require.Contains(t, buf.String(), tc.expectedLine)
			require.Contains(
				t, buf.String(), `connected to RPC	{"providerURL": "`+server.URL+`"}`,
			)
			require.Contains(t, buf.String(), `"stakingContractAddress": "0x`)
			require.Contains(t, buf.String(), `"attestContractAddress": "0x`)
			require.NotContains(t, buf.String(), "validationContracts")
			require.Contains(t, buf.String(), `"rewardAddress": "0x789"}`)
		})
	}
}

// Answers the chain head with the given block numbers, one per request. The last one is
// repeated once they run out
type fakeChainHead struct {
	blocks []uint64
	err    error
	// Answers with a header with no block in it, as the feeder client does when the
	// answer is some other JSON object
	noBlock  bool
	requests int
	// Called on every request, when set
	onRequest func()
}

func (f *fakeChainHead) BlockHeader(
	_ context.Context, blockID string,
) (starknet.BlockHeader, error) {
	if blockID != "latest" {
		return starknet.BlockHeader{}, fmt.Errorf("unexpected block id %q", blockID)
	}
	f.requests++
	if f.onRequest != nil {
		f.onRequest()
	}
	if f.err != nil {
		return starknet.BlockHeader{}, f.err
	}
	if f.noBlock {
		return starknet.BlockHeader{Hash: nil, Number: 0}, nil
	}

	return starknet.BlockHeader{
		Hash:   new(felt.Felt),
		Number: f.blocks[min(f.requests, len(f.blocks))-1],
	}, nil
}

func nodeBlock(number uint64) *rpc.BlockHashAndNumberOutput {
	return &rpc.BlockHashAndNumberOutput{Number: number, Hash: nil}
}

func TestWaitUntilSynced(t *testing.T) {
	const (
		notSyncedLine = "node is not synced. Waiting for it to sync before starting"
		syncedLine    = "node is synced\n"
		noHeadLine    = "cannot read the chain head, which the sync check (--sync-check) needs. " +
			"Waiting for the feeder gateway to answer before starting"
		pollInterval = 10 * time.Second
	)

	// Makes the chain head requests fail until `failedPolls` polls have slept. Returns
	// how many times the wait slept
	failChainHead := func(t *testing.T, chainHead *fakeChainHead, failedPolls int) func() int {
		t.Helper()

		chainHead.err = errors.New("503 Service Unavailable")
		sleeps := 0
		sleep := validator.Sleep
		validator.Sleep = func(time.Duration) {
			sleeps++
			if sleeps == failedPolls {
				chainHead.err = nil
			}
		}
		t.Cleanup(func() { validator.Sleep = sleep })

		return func() int { return sleeps }
	}

	newLogger := func(t *testing.T) (log.Logger, *bytes.Buffer) {
		t.Helper()

		var buf bytes.Buffer
		logger, err := log.NewZapLogger(
			log.NewLevel(log.INFO), log.WithWriter(&buf), log.WithColour(false),
		)
		require.NoError(t, err)

		return logger, &buf
	}

	syncedNodes := map[string]uint64{
		"Node already synced":                    350,
		"Node behind by less than the threshold": 341,
		"Node ahead of the chain head":           400,
	}
	for name, latestBlock := range syncedNodes {
		t.Run(name, func(t *testing.T) {
			provider := mocks.NewMockRPCProvider(gomock.NewController(t))
			provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nodeBlock(latestBlock), nil)
			chainHead := &fakeChainHead{blocks: []uint64{350}}
			sleeps := recordSleeps(t)
			logger, buf := newLogger(t)

			err := validator.WaitUntilSynced(t.Context(), provider, chainHead, logger)

			require.NoError(t, err)
			require.Empty(t, sleeps())
			require.Empty(t, buf.String())
		})
	}

	t.Run("Node already synced, at the debug level", func(t *testing.T) {
		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nodeBlock(341), nil)
		chainHead := &fakeChainHead{blocks: []uint64{350}}
		var buf bytes.Buffer
		logger, err := log.NewZapLogger(
			log.NewLevel(log.DEBUG), log.WithWriter(&buf), log.WithColour(false),
		)
		require.NoError(t, err)

		err = validator.WaitUntilSynced(t.Context(), provider, chainHead, logger)

		require.NoError(t, err)
		require.Contains(t, buf.String(), "DEBUG")
		require.Contains(
			t, buf.String(),
			`node is synced	{"currentBlock": 341, "highestBlock": 350, "blocksBehind": 9}`,
		)
	})

	t.Run("Node behind for a while", func(t *testing.T) {
		const behindPolls = 8
		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		gomock.InOrder(
			provider.EXPECT().BlockHashAndNumber(gomock.Any()).
				Return(nodeBlock(100), nil).Times(behindPolls),
			provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nodeBlock(350), nil),
		)
		chainHead := &fakeChainHead{blocks: []uint64{350}}
		sleeps := recordSleeps(t)
		logger, buf := newLogger(t)

		err := validator.WaitUntilSynced(t.Context(), provider, chainHead, logger)

		require.NoError(t, err)
		require.Equal(t, slices.Repeat([]time.Duration{pollInterval}, behindPolls), sleeps())
		logs := buf.String()
		// Logged on the first poll and on the 7th
		require.Equal(t, 2, strings.Count(logs, notSyncedLine))
		require.Equal(t, 2, strings.Count(
			logs, `{"currentBlock": 100, "highestBlock": 350, "blocksBehind": 250}`,
		))
		require.Equal(t, 1, strings.Count(logs, syncedLine))
		require.Greater(
			t, strings.Index(logs, syncedLine), strings.LastIndex(logs, notSyncedLine),
		)
	})

	t.Run("Node behind by the threshold, then by less", func(t *testing.T) {
		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		gomock.InOrder(
			provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nodeBlock(340), nil),
			provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nodeBlock(341), nil),
		)
		chainHead := &fakeChainHead{blocks: []uint64{350}}
		sleeps := recordSleeps(t)
		logger, buf := newLogger(t)

		err := validator.WaitUntilSynced(t.Context(), provider, chainHead, logger)

		require.NoError(t, err)
		require.Equal(t, []time.Duration{pollInterval}, sleeps())
		require.Contains(t, buf.String(), `"blocksBehind": 10}`)
	})

	t.Run("Node with no blocks yet", func(t *testing.T) {
		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		gomock.InOrder(
			provider.EXPECT().BlockHashAndNumber(gomock.Any()).
				Return(nil, &rpcerr.RPCError{Code: 32, Message: "There are no blocks"}),
			provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nodeBlock(350), nil),
		)
		chainHead := &fakeChainHead{blocks: []uint64{350}}
		sleeps := recordSleeps(t)
		logger, buf := newLogger(t)

		err := validator.WaitUntilSynced(t.Context(), provider, chainHead, logger)

		require.NoError(t, err)
		require.Equal(t, []time.Duration{pollInterval}, sleeps())
		require.Contains(
			t, buf.String(), `{"currentBlock": 0, "highestBlock": 350, "blocksBehind": 350}`,
		)
	})

	t.Run("Node request fails", func(t *testing.T) {
		nodeErr := errors.New("some RPC error")
		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nil, nodeErr)
		chainHead := &fakeChainHead{blocks: []uint64{350}}
		sleeps := recordSleeps(t)

		err := validator.WaitUntilSynced(
			t.Context(), provider, chainHead, log.NewNopZapLogger(),
		)

		require.ErrorIs(t, err, nodeErr)
		require.NotErrorIs(t, err, validator.ErrChainHead)
		require.Empty(t, sleeps())
		require.Zero(t, chainHead.requests)
	})

	t.Run("Node request is given 30s to answer", func(t *testing.T) {
		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).DoAndReturn(
			func(ctx context.Context) (*rpc.BlockHashAndNumberOutput, error) {
				deadline, ok := ctx.Deadline()
				assert.True(t, ok)
				assert.InDelta(t, 30*time.Second, time.Until(deadline), float64(time.Second))

				return nodeBlock(350), nil
			},
		)
		chainHead := &fakeChainHead{blocks: []uint64{350}}

		err := validator.WaitUntilSynced(
			t.Context(), provider, chainHead, log.NewNopZapLogger(),
		)

		require.NoError(t, err)
	})

	t.Run("Node never answers", func(t *testing.T) {
		validator.UseSyncNodeTimeout(t, 20*time.Millisecond)
		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).DoAndReturn(
			func(ctx context.Context) (*rpc.BlockHashAndNumberOutput, error) {
				<-ctx.Done()

				return nil, ctx.Err()
			},
		)
		chainHead := &fakeChainHead{blocks: []uint64{350}}
		sleeps := recordSleeps(t)

		err := validator.WaitUntilSynced(
			hangGuard(t), provider, chainHead, log.NewNopZapLogger(),
		)

		require.EqualError(
			t, err, "no answer from the node after 20ms: context deadline exceeded",
		)
		require.NotErrorIs(t, err, validator.ErrChainHead)
		require.Empty(t, sleeps())
		require.Zero(t, chainHead.requests)
	})

	t.Run("Node with no blocks answering at the deadline is not a timeout", func(t *testing.T) {
		validator.UseSyncNodeTimeout(t, 20*time.Millisecond)
		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		gomock.InOrder(
			provider.EXPECT().BlockHashAndNumber(gomock.Any()).DoAndReturn(
				func(ctx context.Context) (*rpc.BlockHashAndNumberOutput, error) {
					<-ctx.Done()

					return nil, rpc.ErrNoBlocks
				},
			),
			provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nodeBlock(350), nil),
		)
		chainHead := &fakeChainHead{blocks: []uint64{350}}
		sleeps := recordSleeps(t)
		logger, buf := newLogger(t)

		err := validator.WaitUntilSynced(hangGuard(t), provider, chainHead, logger)

		require.NoError(t, err)
		require.Equal(t, []time.Duration{pollInterval}, sleeps())
		require.Contains(
			t, buf.String(), `{"currentBlock": 0, "highestBlock": 350, "blocksBehind": 350}`,
		)
	})

	t.Run("Node request stopped by the context is not a timeout", func(t *testing.T) {
		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		ctx, cancel := context.WithCancel(t.Context())
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).DoAndReturn(
			func(nodeCtx context.Context) (*rpc.BlockHashAndNumberOutput, error) {
				cancel()
				<-nodeCtx.Done()

				return nil, nodeCtx.Err()
			},
		)
		chainHead := &fakeChainHead{blocks: []uint64{350}}

		err := validator.WaitUntilSynced(ctx, provider, chainHead, log.NewNopZapLogger())

		require.EqualError(t, err, "context canceled")
		require.Zero(t, chainHead.requests)
	})

	t.Run("Chain head request fails, then answers", func(t *testing.T) {
		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nodeBlock(350), nil).Times(2)
		chainHead := &fakeChainHead{blocks: []uint64{350}}
		sleeps := failChainHead(t, chainHead, 1)
		logger, buf := newLogger(t)

		err := validator.WaitUntilSynced(t.Context(), provider, chainHead, logger)

		require.NoError(t, err)
		require.Equal(t, 1, sleeps())
		logs := buf.String()
		require.Contains(t, logs, "WARN")
		require.Contains(
			t, logs,
			noHeadLine+"\t"+`{"error": "feeder gateway request failed: 503 Service Unavailable"}`,
		)
		require.NotContains(t, logs, notSyncedLine)
		require.Greater(t, strings.Index(logs, syncedLine), strings.Index(logs, noHeadLine))
	})

	t.Run("Chain head answer with no block, then with one", func(t *testing.T) {
		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		// A node at block 0 is not synced with an answer that has no block number
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nodeBlock(0), nil)
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nodeBlock(350), nil)
		chainHead := &fakeChainHead{blocks: []uint64{350}, noBlock: true}
		sleeps := 0
		sleep := validator.Sleep
		validator.Sleep = func(time.Duration) {
			sleeps++
			chainHead.noBlock = false
		}
		t.Cleanup(func() { validator.Sleep = sleep })
		logger, buf := newLogger(t)

		err := validator.WaitUntilSynced(t.Context(), provider, chainHead, logger)

		require.NoError(t, err)
		require.Equal(t, 1, sleeps)
		require.Equal(t, 2, chainHead.requests)
		logs := buf.String()
		require.Contains(
			t, logs,
			noHeadLine+"\t"+`{"error": "feeder gateway request failed: the answer has no block"}`,
		)
		require.NotContains(t, logs, notSyncedLine)
		require.Greater(t, strings.Index(logs, syncedLine), strings.Index(logs, noHeadLine))
	})

	t.Run("Chain head request fails for a while", func(t *testing.T) {
		const failedPolls = 8
		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).
			Return(nodeBlock(350), nil).Times(failedPolls + 1)
		chainHead := &fakeChainHead{blocks: []uint64{350}}
		sleeps := failChainHead(t, chainHead, failedPolls)
		logger, buf := newLogger(t)

		err := validator.WaitUntilSynced(t.Context(), provider, chainHead, logger)

		require.NoError(t, err)
		require.Equal(t, failedPolls, sleeps())
		// Logged on the first poll and on the 7th
		require.Equal(t, 2, strings.Count(buf.String(), noHeadLine))
		require.Equal(t, 1, strings.Count(buf.String(), syncedLine))
	})

	t.Run("Chain head request times out for a while", func(t *testing.T) {
		const (
			failedPolls = 8
			// 3 tries of 5s each, with waits of 0.5s and 1s in between
			requestTime = 16500 * time.Millisecond
		)
		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).
			Return(nodeBlock(350), nil).Times(failedPolls + 1)
		clock := time.Unix(0, 0)
		now := validator.Now
		validator.Now = func() time.Time { return clock }
		t.Cleanup(func() { validator.Now = now })
		chainHead := &fakeChainHead{blocks: []uint64{350}}
		chainHead.onRequest = func() {
			if chainHead.err != nil {
				clock = clock.Add(requestTime)
			}
		}
		sleeps := failChainHead(t, chainHead, failedPolls)
		logger, buf := newLogger(t)

		err := validator.WaitUntilSynced(t.Context(), provider, chainHead, logger)

		require.NoError(t, err)
		require.Equal(t, failedPolls, sleeps())
		// A poll takes 26.5s, so it is logged on the 1st poll, the 4th and the 7th
		require.Equal(t, 3, strings.Count(buf.String(), noHeadLine))
	})

	t.Run("Chain head request fails while the node is behind", func(t *testing.T) {
		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		gomock.InOrder(
			provider.EXPECT().BlockHashAndNumber(gomock.Any()).
				Return(nodeBlock(100), nil).Times(3),
			provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nodeBlock(350), nil),
		)
		chainHead := &fakeChainHead{blocks: []uint64{350}}
		// The chain head is read on the 1st poll, fails on the 2nd and is read again from
		// the 3rd on
		sleeps := 0
		sleep := validator.Sleep
		validator.Sleep = func(time.Duration) {
			sleeps++
			chainHead.err = nil
			if sleeps == 1 {
				chainHead.err = errors.New("timed out")
			}
		}
		t.Cleanup(func() { validator.Sleep = sleep })
		logger, buf := newLogger(t)

		err := validator.WaitUntilSynced(t.Context(), provider, chainHead, logger)

		// The node being behind does not let it start, whatever the chain head requests do
		require.NoError(t, err)
		require.Equal(t, 3, sleeps)
		logs := buf.String()
		// Logged less than a minute before, so not again once the chain head is back
		require.Equal(t, 1, strings.Count(logs, notSyncedLine))
		require.Equal(t, 1, strings.Count(logs, noHeadLine))
		require.Less(t, strings.Index(logs, notSyncedLine), strings.Index(logs, noHeadLine))
		require.Greater(t, strings.Index(logs, syncedLine), strings.Index(logs, noHeadLine))
	})

	t.Run("Chain head request fails every other poll", func(t *testing.T) {
		const polls = 8
		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		gomock.InOrder(
			provider.EXPECT().BlockHashAndNumber(gomock.Any()).
				Return(nodeBlock(100), nil).Times(polls),
			provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nodeBlock(350), nil),
		)
		chainHead := &fakeChainHead{blocks: []uint64{350}}
		sleeps := 0
		sleep := validator.Sleep
		validator.Sleep = func(time.Duration) {
			sleeps++
			chainHead.err = nil
			if sleeps%2 == 1 {
				chainHead.err = errors.New("timed out")
			}
		}
		t.Cleanup(func() { validator.Sleep = sleep })
		logger, buf := newLogger(t)

		err := validator.WaitUntilSynced(t.Context(), provider, chainHead, logger)

		require.NoError(t, err)
		require.Equal(t, polls, sleeps)
		// Each line once a minute, not once per change: the node being behind on the 1st
		// poll and the 7th, the chain head on the 2nd and the 8th
		require.Equal(t, 2, strings.Count(buf.String(), notSyncedLine))
		require.Equal(t, 2, strings.Count(buf.String(), noHeadLine))
	})

	t.Run("Context cancelled while waiting", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).Return(nodeBlock(100), nil).Times(1)
		chainHead := &fakeChainHead{blocks: []uint64{350}}
		sleep := validator.Sleep
		validator.Sleep = func(time.Duration) { cancel() }
		t.Cleanup(func() { validator.Sleep = sleep })

		err := validator.WaitUntilSynced(ctx, provider, chainHead, log.NewNopZapLogger())

		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("Context cancelled during the chain head request", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		provider := mocks.NewMockRPCProvider(gomock.NewController(t))
		provider.EXPECT().BlockHashAndNumber(gomock.Any()).DoAndReturn(
			func(context.Context) (*rpc.BlockHashAndNumberOutput, error) {
				cancel()

				return nodeBlock(100), nil
			},
		)
		chainHead := &fakeChainHead{err: context.Canceled}
		logger, buf := newLogger(t)

		err := validator.WaitUntilSynced(ctx, provider, chainHead, logger)

		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, buf.String())
	})
}

func TestNewSyncCheck(t *testing.T) {
	newConfig := func(serverURL string, syncCheck *bool) config.Config {
		return config.Config{
			Provider:  config.Provider{HTTP: serverURL, WS: "ws://localhost:1"},
			Signer:    config.Signer{OperationalAddress: "0x456", PrivKey: "0x123"},
			SyncCheck: syncCheck,
		}
	}
	newLogger := func(t *testing.T) (log.Logger, *bytes.Buffer) {
		t.Helper()

		var buf bytes.Buffer
		logger, err := log.NewZapLogger(
			log.NewLevel(log.INFO), log.WithWriter(&buf), log.WithColour(false),
		)
		require.NoError(t, err)

		return logger, &buf
	}

	for name, syncCheck := range map[string]*bool{"Not set": nil, "Disabled": new(false)} {
		t.Run(name+" starts without checking the node", func(t *testing.T) {
			var syncRequests atomic.Int64
			server := validator.MockRPCServer(t, validator.MockRPC{
				OnRequest: func(method string, _ []json.RawMessage) {
					if method == latestBlockMethod {
						syncRequests.Add(1)
					}
				},
			})
			feeder := httptest.NewServer(http.HandlerFunc(
				func(http.ResponseWriter, *http.Request) { syncRequests.Add(1) },
			))
			t.Cleanup(feeder.Close)
			validator.UseFeeder(t, feeder.URL)
			conf := newConfig(server.URL, syncCheck)
			logger, buf := newLogger(t)

			_, err := validator.New(t.Context(), &conf, new(config.StarknetConfig), logger)

			require.NoError(t, err)
			require.Zero(t, syncRequests.Load())
			require.NotContains(t, buf.String(), "synced")
		})
	}

	t.Run("Enabled checks the node against the feeder gateway", func(t *testing.T) {
		server := validator.MockRPCServer(t, validator.MockRPC{})
		validator.UseFeeder(t, server.URL)
		conf := newConfig(server.URL, new(true))
		logger, buf := newLogger(t)

		_, err := validator.New(t.Context(), &conf, new(config.StarknetConfig), logger)

		require.NoError(t, err)
		require.Contains(
			t, buf.String(), "checking that the node is synced with the chain head\t"+
				`{"feederGateway": "`+server.URL+`"}`,
		)
	})

	t.Run("Enabled on a chain with no known feeder gateway fails", func(t *testing.T) {
		server := validator.MockRPCServer(t, validator.MockRPC{
			Results: map[string]string{"starknet_chainId": `"0x534e5f435553544f4d"`}, // SN_CUSTOM
		})
		conf := newConfig(server.URL, new(true))

		_, err := validator.New(
			t.Context(), &conf, new(config.StarknetConfig), log.NewNopZapLogger(),
		)

		require.EqualError(
			t, err, `the sync check is not available for chain id "SN_CUSTOM" (the feeder `+
				"gateway is known only for SN_MAIN and SN_SEPOLIA): disable --sync-check",
		)
		require.NotErrorIs(t, err, validator.ErrTransient)
	})

	t.Run("Enabled waits for a feeder gateway answer that has a block", func(t *testing.T) {
		server := validator.MockRPCServer(t, validator.MockRPC{})
		// The first answer is a JSON object that is not a block
		var feederRequests atomic.Int64
		feeder := httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, _ *http.Request) {
				body := `{"block_hash": "0x1", "block_number": 100}`
				if feederRequests.Add(1) == 1 {
					body = `{"code": "StarknetErrorCode.BLOCK_NOT_FOUND", "message": "not found"}`
				}
				_, err := w.Write([]byte(body))
				assert.NoError(t, err)
			},
		))
		t.Cleanup(feeder.Close)
		validator.UseFeeder(t, feeder.URL)
		sleeps := recordSleeps(t)
		conf := newConfig(server.URL, new(true))
		logger, buf := newLogger(t)

		_, err := validator.New(t.Context(), &conf, new(config.StarknetConfig), logger)

		require.NoError(t, err)
		require.Equal(t, []time.Duration{10 * time.Second}, sleeps())
		require.Equal(t, int64(2), feederRequests.Load())
		logs := buf.String()
		noBlockAt := strings.Index(
			logs, `{"error": "feeder gateway request failed: the answer has no block"}`,
		)
		require.GreaterOrEqual(t, noBlockAt, 0)
		require.Greater(t, strings.Index(logs, "node is synced\n"), noBlockAt)
	})

	t.Run("Enabled with a node that never answers is a transient failure", func(t *testing.T) {
		validator.UseSyncNodeTimeout(t, 50*time.Millisecond)
		release := make(chan struct{})
		server := validator.MockRPCServer(t, validator.MockRPC{
			OnRequest: func(method string, _ []json.RawMessage) {
				if method == latestBlockMethod {
					<-release
				}
			},
		})
		// Runs before the server is closed, which waits for its requests to end
		t.Cleanup(func() { close(release) })
		validator.UseFeeder(t, server.URL)
		conf := newConfig(server.URL, new(true))

		_, err := validator.New(
			hangGuard(t), &conf, new(config.StarknetConfig), log.NewNopZapLogger(),
		)

		require.ErrorContains(
			t, err, "waiting for node to sync: no answer from the node after 50ms: ",
		)
		// So it is retried like the other startup requests that fail
		require.ErrorIs(t, err, validator.ErrTransient)
	})
}

func TestNewChainHeadReader(t *testing.T) {
	for _, chainID := range []string{"SN_MAIN", "SN_SEPOLIA"} {
		require.NotNil(t, validator.NewChainHeadReader(chainID), chainID)
	}
	require.Nil(t, validator.NewChainHeadReader("SN_CUSTOM"))
}

func TestChainHeadReaderRequest(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.String())
		_, err := w.Write([]byte(`{"block_hash": "0x1", "block_number": 350}`))
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)
	validator.UseFeeder(t, server.URL+"/feeder_gateway/")

	header, err := validator.NewChainHeadReader("SN_SEPOLIA").BlockHeader(t.Context(), "latest")

	require.NoError(t, err)
	require.Equal(t, uint64(350), header.Number)
	require.Equal(t, []string{
		"GET /feeder_gateway/get_block?blockNumber=latest&headerOnly=true",
	}, requests)
	require.Zero(t, http.DefaultClient.Timeout)
}
