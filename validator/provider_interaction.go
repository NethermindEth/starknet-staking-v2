package validator

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/NethermindEth/starknet.go/client"
	"github.com/NethermindEth/starknet.go/client/rpcerr"
	"github.com/NethermindEth/starknet.go/rpc"
	"github.com/cockroachdb/errors"
	"go.uber.org/zap"
)

var supportedSpecVersions = []string{"0.10.2", "0.10.3", "0.10.4"}

const (
	specVersionTimeout     = 30 * time.Second
	headersFeedCapacity    = 16
	requiredRPCVersion     = "v0.10"
	requiredRPCPathSegment = "v0_10"
)

var ErrTransient = errors.New("transient error")

type transientError struct {
	err error
}

func (e transientError) Error() string { return e.err.Error() }

func (e transientError) Unwrap() error { return e.err }

func (e transientError) Is(target error) bool { return target == ErrTransient }

func transient(err error) error {
	return transientError{err: err}
}

func markIfTransient(err error) error {
	var rpcErr *rpcerr.RPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == rpcerr.InternalError {
		return transient(err)
	}

	return err
}

// Returns a new Starknet.Go RPC Provider
func NewProvider(
	ctx context.Context,
	providerURL string,
	logger log.Logger,
) (*rpc.Provider, error) {
	nodeSpecVersion, err := fetchSpecVersion(ctx, providerURL)
	if err != nil {
		return nil, err
	}
	if versionErr := checkSpecVersion(providerURL, nodeSpecVersion); versionErr != nil {
		return nil, versionErr
	}

	provider, err := rpc.NewProvider(ctx, providerURL)
	if errors.Is(err, rpc.ErrIncompatibleVersion) {
		logger.Warn(
			"node implements a different JSON-RPC specification than Starknet.Go targets",
			zap.String("providerURL", redactURL(providerURL)),
			zap.String("nodeSpecVersion", nodeSpecVersion),
		)
	} else if err != nil {
		return nil, markIfTransient(
			errors.Errorf("cannot create RPC provider at %s: %w", redactURL(providerURL), err),
		)
	}

	logger.Info("connected to RPC", zap.String("providerURL", redactURL(providerURL)))

	return provider, nil
}

const (
	syncPollInterval = 10 * time.Second
	// While waiting, each log line is repeated at most this often
	syncLogInterval = time.Minute
)

// Polls the node until its latest block is close to the chain head reported by the
// sequencer. It keeps polling while the chain head cannot be read, since without it
// there is no way to tell whether the node is synced
func WaitUntilSynced(
	ctx context.Context, provider rpc.RPCProvider, chainHead ChainHeadReader, logger log.Logger,
) error {
	// Time waited since each line was last logged. They start at the interval, so the
	// first one of each is logged at once
	sinceBehindLog, sinceNoHeadLog := syncLogInterval, syncLogInterval
	for polls := 0; ; polls++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		start := Now()
		nodeBlock, headBlock, err := readSyncProgress(ctx, provider, chainHead)
		// The requests are counted as well, since they take long when the feeder gateway
		// times out
		pollTime := Now().Sub(start) + syncPollInterval

		if errors.Is(err, ErrChainHead) && ctx.Err() == nil {
			if sinceNoHeadLog >= syncLogInterval {
				logger.Warn(
					"cannot read the chain head, which the sync check (--sync-check) needs. "+
						"Waiting for the feeder gateway to answer before starting",
					zap.Error(err),
				)
				sinceNoHeadLog = 0
			}
			sinceNoHeadLog += pollTime
			sinceBehindLog += pollTime
			Sleep(syncPollInterval)

			continue
		}
		if err != nil {
			return err
		}

		behind := blocksBehind(nodeBlock, headBlock)
		if behind < blocksBehindWarnThreshold {
			if polls > 0 {
				logger.Info("node is synced")
			} else {
				// The usual case, which needs no info log
				logger.Debug(
					"node is synced",
					zap.Uint64("currentBlock", nodeBlock),
					zap.Uint64("highestBlock", headBlock),
					zap.Uint64("blocksBehind", behind),
				)
			}

			return nil
		}

		if sinceBehindLog >= syncLogInterval {
			logger.Info(
				"node is not synced. Waiting for it to sync before starting",
				zap.Uint64("currentBlock", nodeBlock),
				zap.Uint64("highestBlock", headBlock),
				zap.Uint64("blocksBehind", behind),
			)
			sinceBehindLog = 0
		}
		sinceBehindLog += pollTime
		sinceNoHeadLog += pollTime

		Sleep(syncPollInterval)
	}
}

// Returns how many blocks the node is behind the chain head, 0 when it is ahead of it
func blocksBehind(nodeBlock, headBlock uint64) uint64 {
	if headBlock <= nodeBlock {
		return 0
	}

	return headBlock - nodeBlock
}

func fetchSpecVersion(ctx context.Context, providerURL string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, specVersionTimeout)
	defer cancel()

	rpcClient, err := client.DialOptions(ctx, providerURL)
	if err != nil {
		return "", providerRequestError(providerURL, err)
	}
	defer rpcClient.Close()

	var nodeSpecVersion string
	err = rpcClient.CallContextWithSliceArgs(ctx, &nodeSpecVersion, "starknet_specVersion")
	if err != nil {
		return "", providerRequestError(providerURL, err)
	}

	return nodeSpecVersion, nil
}

func providerRequestError(rawProviderURL string, err error) error {
	providerURL := redactURL(rawProviderURL)
	var httpErr client.HTTPError
	var urlErr *url.Error
	var rpcErr client.Error

	switch {
	case errors.As(err, &httpErr):
		reachErr := errors.Errorf(
			"cannot reach RPC provider at %s: HTTP %s", providerURL, httpErr.Status,
		)
		if httpErr.StatusCode == http.StatusNotFound {
			reachErr = errors.Errorf("%w (check the URL path)", reachErr)
		}
		if isRetryableHTTPStatus(httpErr.StatusCode) {
			return transient(reachErr)
		}

		return reachErr
	case errors.As(err, &urlErr) && urlErr.Op == "parse":
		return errors.Errorf("invalid RPC provider URL: %s", urlErr.Err)
	case errors.As(err, &urlErr):
		reachErr := errors.Errorf(
			"cannot reach RPC provider at %s: %s", providerURL, describeNetError(urlErr.Err),
		)
		if isTLSError(urlErr.Err) {
			return reachErr
		}

		return transient(reachErr)
	case errors.Is(err, context.DeadlineExceeded):
		return transient(errors.Errorf(
			"cannot reach RPC provider at %s: no answer after %s", providerURL, specVersionTimeout,
		))
	case errors.As(err, &rpcErr):
		answerErr := errors.Errorf(
			"RPC provider at %s answered the spec version request with error %d: %s",
			providerURL, rpcErr.ErrorCode(), rpcErr.Error(),
		)
		if rpcErr.ErrorCode() == rpcerr.InternalError {
			return transient(answerErr)
		}

		return answerErr
	default:
		return errors.Errorf("cannot create RPC provider at %s: %w", providerURL, err)
	}
}

func isTLSError(err error) bool {
	if errors.Is(err, http.ErrSchemeMismatch) {
		return true
	}

	var recordErr tls.RecordHeaderError
	var verificationErr *tls.CertificateVerificationError
	var authorityErr x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var invalidErr x509.CertificateInvalidError

	return errors.As(err, &recordErr) ||
		errors.As(err, &verificationErr) ||
		errors.As(err, &authorityErr) ||
		errors.As(err, &hostnameErr) ||
		errors.As(err, &invalidErr)
}

const (
	redactedText            = "REDACTED"
	minSecretPathSegmentLen = 16
)

func redactURL(rawURL string) string {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return "<invalid URL>"
	}

	redacted := false
	if parsedURL.User != nil {
		parsedURL.User = url.User(redactedText)
		redacted = true
	}
	if parsedURL.RawQuery != "" {
		keys := slices.Sorted(maps.Keys(parsedURL.Query()))
		for i, key := range keys {
			keys[i] = key + "=" + redactedText
		}
		parsedURL.RawQuery = strings.Join(keys, "&")
		redacted = true
	}
	segments := strings.Split(parsedURL.Path, "/")
	for i, segment := range segments {
		if len(segment) >= minSecretPathSegmentLen {
			segments[i] = redactedText
			redacted = true
		}
	}
	if !redacted {
		return rawURL
	}
	parsedURL.Path = strings.Join(segments, "/")
	parsedURL.RawPath = ""
	parsedURL.Fragment = ""

	return parsedURL.String()
}

var urlInText = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"'\\]+`)

func redactURLsIn(text string) string {
	return urlInText.ReplaceAllStringFunc(text, func(match string) string {
		trimmed := strings.TrimRight(match, ":,.;)]")
		if _, err := url.Parse(trimmed); err != nil {
			return match
		}

		return redactURL(trimmed) + match[len(trimmed):]
	})
}

type redactedURLsError struct {
	err error
}

func (e redactedURLsError) Error() string { return redactURLsIn(e.err.Error()) }

func (e redactedURLsError) Unwrap() error { return e.err }

func redactErrorURLs(err error) error {
	if err == nil {
		return nil
	}

	return redactedURLsError{err: err}
}

func isRetryableHTTPStatus(statusCode int) bool {
	return statusCode >= http.StatusInternalServerError ||
		statusCode == http.StatusRequestTimeout ||
		statusCode == http.StatusTooManyRequests
}

func describeNetError(err error) string {
	var dnsErr *net.DNSError
	var netErr net.Error

	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.As(err, &dnsErr):
		return fmt.Sprintf("cannot resolve host %s (%s)", dnsErr.Name, dnsErr.Err)
	case errors.As(err, &netErr) && netErr.Timeout():
		return "connection timed out"
	default:
		return err.Error()
	}
}

func checkSpecVersion(rawProviderURL, nodeSpecVersion string) error {
	providerURL := redactURL(rawProviderURL)
	version, err := semver.StrictNewVersion(strings.TrimPrefix(nodeSpecVersion, "v"))
	if err != nil {
		return errors.Errorf(
			"the node at %s reports an RPC version the validator cannot read (%q). "+
				"The validator needs RPC %s",
			providerURL, nodeSpecVersion, requiredRPCVersion,
		)
	}

	release := fmt.Sprintf("%d.%d.%d", version.Major(), version.Minor(), version.Patch())
	if slices.Contains(supportedSpecVersions, release) {
		return nil
	}

	nodeRPCVersion := fmt.Sprintf("v%d.%d", version.Major(), version.Minor())
	if nodeRPCVersion == requiredRPCVersion {
		return errors.Errorf(
			"the node at %s uses RPC v%s, which the validator does not support. "+
				"To fix it, update the node and the validator to their latest releases",
			providerURL, version,
		)
	}

	return errors.Errorf(
		"the node at %s uses RPC %s, but the validator needs RPC %s. To fix it, %s",
		providerURL, nodeRPCVersion, requiredRPCVersion, rpcURLFix(providerURL, version),
	)
}

func rpcURLFix(providerURL string, nodeVersion *semver.Version) string {
	genericFix := fmt.Sprintf(
		"point both provider URLs (HTTP and WS) at the node's RPC %s endpoint", requiredRPCVersion,
	)
	parsedURL, err := url.Parse(providerURL)
	if err != nil || parsedURL.Host == "" {
		return genericFix
	}
	parsedURL.RawPath = ""

	nodePathSegment := fmt.Sprintf("v%d_%d", nodeVersion.Major(), nodeVersion.Minor())
	segments := strings.Split(parsedURL.Path, "/")
	if i := slices.Index(segments, nodePathSegment); i >= 0 {
		segments[i] = requiredRPCPathSegment
		parsedURL.Path = strings.Join(segments, "/")

		return fmt.Sprintf(
			"change %s to %s in both provider URLs (HTTP and WS), for example %s",
			nodePathSegment, requiredRPCPathSegment, parsedURL,
		)
	}

	if strings.Trim(parsedURL.Path, "/") == "" {
		parsedURL.Path = "/rpc/" + requiredRPCPathSegment

		return fmt.Sprintf(
			"add %s to the end of both provider URLs (HTTP and WS), for example %s",
			parsedURL.Path, parsedURL,
		)
	}

	return genericFix
}

func checkWSProviderURL(wsProviderURL string) error {
	parsedURL, err := url.Parse(wsProviderURL)
	if err != nil {
		return errors.New("invalid WS provider URL")
	}
	if parsedURL.Scheme != "ws" && parsedURL.Scheme != "wss" {
		return errors.Errorf(
			"WS provider URL must use ws:// or wss://, got %q", redactURL(wsProviderURL),
		)
	}

	return nil
}

// Returns a Go channel where BlockHeaders are received
func SubscribeToBlockHeaders(
	ctx context.Context,
	wsProviderURL string,
	logger log.Logger,
) (
	*rpc.WsProvider,
	chan *rpc.BlockHeader,
	*client.ClientSubscription,
	error,
) {
	logger.Debug(
		"initialising websocket connection", zap.String("wsProviderURL", redactURL(wsProviderURL)),
	)
	// This needs a timeout or something
	wsProvider, err := rpc.NewWebsocketProvider(ctx, wsProviderURL)
	if err != nil {
		return nil, nil, nil, errors.Errorf(
			"dialling WS provider at %s: %w", redactURL(wsProviderURL), err,
		)
	}

	logger.Debug("Subscribing to new block headers...")
	headersFeed := make(chan *rpc.BlockHeader, headersFeedCapacity)
	clientSubscription, err := wsProvider.SubscribeNewHeads(
		ctx, headersFeed, new(rpc.SubscriptionBlockID).WithLatestTag(),
	)
	if err != nil {
		return nil, nil, nil, errors.Errorf("subscribing to new block headers: %w", err)
	}

	logger.Info(
		"subscribed to new block header",
		zap.String("subscriptionID", clientSubscription.ID()),
	)

	return wsProvider, headersFeed, clientSubscription, nil
}
