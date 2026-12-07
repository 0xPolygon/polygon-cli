package loadtest

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/0xPolygon/polygon-cli/bindings/tester"
	"github.com/0xPolygon/polygon-cli/bindings/tokens"
	"github.com/0xPolygon/polygon-cli/loadtest/config"
	"github.com/0xPolygon/polygon-cli/loadtest/gasmanager"
	"github.com/0xPolygon/polygon-cli/loadtest/mode"
	"github.com/0xPolygon/polygon-cli/loadtest/modes"
	"github.com/0xPolygon/polygon-cli/loadtest/uniswapv3"
	"github.com/0xPolygon/polygon-cli/util"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/rs/zerolog/log"
	"golang.org/x/time/rate"
)

// Runner handles the execution of a load test.
type Runner struct {
	cfg         *config.Config
	accountPool *AccountPool
	deps        *mode.Dependencies
	results     []Sample
	resultsMu   sync.RWMutex
	rl          *rate.Limiter
	randSrc     *rand.Rand

	startBlockNumber uint64
	finalBlockNumber uint64

	// reverseTxsPerAccount is the size of each account's descending nonce
	// range when --reverse-nonce-order is enabled. Computed and validated in
	// initAccountPool, applied via PrepareReverseNonces in mainLoop.
	reverseTxsPerAccount uint64

	// Mode execution
	modes             []mode.Runner
	waitBaseFeeToDrop atomic.Bool

	// Gas manager
	gasVault  *gasmanager.GasVault
	gasPricer *gasmanager.GasPricer

	// Preconf tracker
	preconfTracker *PreconfTracker

	// Clients. sendClient/sendRPCClient are used only to broadcast
	// transactions; they alias client/rpcClient unless --send-rpc-url is set.
	client        *ethclient.Client
	rpcClient     *ethrpc.Client
	sendClient    *ethclient.Client
	sendRPCClient *ethrpc.Client

	// Gas price caching
	cachedBlockNumber       *uint64
	cachedGasPriceLock      sync.Mutex
	cachedGasPrice          *big.Int
	cachedGasPriceBlock     uint64 // block at which suggestMaxFeePerGas last changed cachedGasPrice
	cachedGasTipCap         *big.Int
	cachedLatestBlockNumber uint64
	cachedLatestBlockTime   time.Time
	cachedLatestBlockLock   sync.Mutex
}

// NewRunner creates a new Runner with the given configuration.
func NewRunner(cfg *config.Config) (*Runner, error) {
	return &Runner{
		cfg:     cfg,
		results: make([]Sample, 0),
		randSrc: rand.New(rand.NewSource(cfg.Seed)),
	}, nil
}

// dialRPC dials an RPC endpoint with its own HTTP transport, applying the
// configured proxy and custom headers.
func (r *Runner) dialRPC(ctx context.Context, rpcURL string) (*ethrpc.Client, error) {
	connLimit := 2 * int(r.cfg.Concurrency)
	transport := &http.Transport{
		MaxIdleConns:        connLimit,
		MaxIdleConnsPerHost: connLimit,
		MaxConnsPerHost:     connLimit,
	}
	if r.cfg.Proxy != "" {
		proxyURL, err := url.Parse(r.cfg.Proxy)
		if err != nil {
			return nil, errors.New("invalid proxy address: " + r.cfg.Proxy + ": " + err.Error())
		}
		transport.Proxy = http.ProxyURL(proxyURL)
		log.Debug().Stringer("proxyURL", proxyURL).Msg("Transport proxy configured")
	}

	goHTTPClient := &http.Client{Transport: transport}
	rpcOption := ethrpc.WithHTTPClient(goHTTPClient)
	rpc, err := ethrpc.DialOptions(ctx, rpcURL, rpcOption)
	if err != nil {
		return nil, errors.New("unable to dial rpc: " + err.Error())
	}
	rpc.SetHeader("Accept-Encoding", "identity")
	for key, value := range r.cfg.Headers {
		rpc.SetHeader(key, value)
		log.Debug().Str("header", key).Msg("Custom RPC header configured")
	}
	return rpc, nil
}

// Init sets up the runner, including clients and account pool.
func (r *Runner) Init(ctx context.Context) error {
	log.Info().Msg("Initializing load test runner")

	rpc, err := r.dialRPC(ctx, r.cfg.RPCURL)
	if err != nil {
		return err
	}
	r.rpcClient = rpc
	r.client = ethclient.NewClient(rpc)

	if r.cfg.SendRPCURL != "" {
		sendRPC, err := r.dialRPC(ctx, r.cfg.SendRPCURL)
		if err != nil {
			return err
		}
		r.sendRPCClient = sendRPC
		r.sendClient = ethclient.NewClient(sendRPC)
		log.Info().Str("sendRPCURL", r.cfg.SendRPCURL).Msg("Using separate RPC endpoint for transaction broadcast")
	} else {
		r.sendRPCClient = r.rpcClient
		r.sendClient = r.client
	}

	// Initialize dependencies early so mode parsing can use them.
	r.deps = &mode.Dependencies{
		Client:        r.client,
		RPCClient:     r.rpcClient,
		SendClient:    r.sendClient,
		SendRPCClient: r.sendRPCClient,
		RandSource:    r.randSrc,
	}

	// Initialize load test parameters
	if err := r.initParams(ctx); err != nil {
		return err
	}

	// Initialize gas manager if configured
	if err := r.setupGasManager(ctx); err != nil {
		return err
	}

	// Initialize the synchronous submission tracker if configured. It lives on
	// deps because the send helper records into it from inside each mode.
	if r.cfg.SyncTxs {
		r.deps.SyncTracker = mode.NewSyncTracker()
	}

	// Initialize preconf tracker if configured
	if r.cfg.CheckForPreconf {
		r.preconfTracker = NewPreconfTracker(r.client, r.cfg.PreconfStatsFile)
		r.preconfTracker.Start(ctx)
		log.Info().Msg("Preconf tracker initialized")
	}

	return nil
}

func (r *Runner) initParams(ctx context.Context) error {
	log.Info().Msg("Connecting with RPC endpoint to initialize load test parameters")

	// When outputting raw transactions, we don't need to wait for anything to be mined
	if r.cfg.OutputRawTxOnly {
		r.cfg.FireAndForget = true
		log.Debug().Msg("OutputRawTxOnly mode enabled - automatically enabling FireAndForget mode")
	}

	gas, err := r.client.SuggestGasPrice(ctx)
	if err != nil {
		return errors.New("unable to retrieve gas price: " + err.Error())
	}
	log.Trace().Interface("gasprice", gas).Msg("Retrieved current gas price")

	if !r.cfg.LegacyTxMode {
		var gasTipCap *big.Int
		gasTipCap, err = r.client.SuggestGasTipCap(ctx)
		if err != nil {
			return errors.New("unable to retrieve gas tip cap: " + err.Error())
		}
		log.Trace().Interface("gastipcap", gasTipCap).Msg("Retrieved current gas tip cap")
		r.cfg.CurrentGasTipCap = gasTipCap
	}

	trimmedHexPrivateKey := strings.TrimPrefix(r.cfg.PrivateKey, "0x")
	privateKey, err := crypto.HexToECDSA(trimmedHexPrivateKey)
	if err != nil {
		return errors.New("couldn't process the hex private key: " + err.Error())
	}

	blockNumber, err := r.client.BlockNumber(ctx)
	if err != nil {
		return errors.New("couldn't get the current block number: " + err.Error())
	}
	log.Trace().Uint64("blocknumber", blockNumber).Msg("Current Block Number")

	ethAddress := crypto.PubkeyToAddress(privateKey.PublicKey)
	bigBlockNumber := big.NewInt(int64(blockNumber))

	nonce, err := r.client.NonceAt(ctx, ethAddress, bigBlockNumber)
	if err != nil {
		return errors.New("unable to get account nonce: " + err.Error())
	}

	accountBal, err := r.client.BalanceAt(ctx, ethAddress, bigBlockNumber)
	if err != nil {
		return errors.New("unable to get the balance for the account: " + err.Error())
	}
	log.Trace().
		Str("addr", ethAddress.Hex()).
		Interface("balance", accountBal).
		Msg("Funding account balance")

	toAddr := common.HexToAddress(r.cfg.ToAddress)
	amt := new(big.Int).SetUint64(r.cfg.EthAmountInWei)

	header, err := r.client.HeaderByNumber(ctx, nil)
	if err != nil {
		return errors.New("unable to get header: " + err.Error())
	}
	if header.BaseFee != nil {
		r.cfg.ChainSupportBaseFee = true
		log.Debug().Msg("EIP-1559 support detected")
	}

	chainID, err := r.client.ChainID(ctx)
	if err != nil {
		return errors.New("unable to fetch chain ID: " + err.Error())
	}
	log.Trace().Uint64("chainID", chainID.Uint64()).Msg("Detected Chain ID")

	r.cfg.BigGasPriceMultiplier = big.NewFloat(r.cfg.GasPriceMultiplier)

	if r.cfg.LegacyTxMode && r.cfg.ForcePriorityGasPrice > 0 {
		log.Warn().Msg("Cannot set priority gas price in legacy mode")
	}
	if r.cfg.ForceGasPrice < r.cfg.ForcePriorityGasPrice {
		return errors.New("max priority fee per gas higher than max fee per gas")
	}

	if r.cfg.AdaptiveRateLimit && r.cfg.EthCallOnly {
		return errors.New("the adaptive rate limit is based on the pending transaction pool. It doesn't use this feature while also using call only")
	}

	contractAddr := common.HexToAddress(r.cfg.ContractAddress)
	r.cfg.ContractETHAddress = &contractAddr

	r.cfg.ToETHAddress = &toAddr
	r.cfg.SendAmount = amt
	r.cfg.CurrentGasPrice = gas
	r.cfg.CurrentNonce = &nonce
	r.cfg.ECDSAPrivateKey = privateKey
	r.cfg.FromETHAddress = &ethAddress
	if r.cfg.ChainID == 0 {
		r.cfg.ChainID = chainID.Uint64()
	}

	// Parse modes before account pool init so RPC mode can force call-only behavior.
	if err := r.parseModes(ctx); err != nil {
		return err
	}

	// Initialize account pool
	if err := r.initAccountPool(ctx); err != nil {
		return err
	}

	return nil
}

func (r *Runner) initAccountPool(ctx context.Context) error {
	ecdsaPrivateKey := r.cfg.ECDSAPrivateKey

	nonceFetchConcurrency := r.cfg.Concurrency
	if r.cfg.NonceFetchConcurrency > 0 {
		nonceFetchConcurrency = r.cfg.NonceFetchConcurrency
	}

	apCfg := &AccountPoolConfig{
		FundingPrivateKey:         ecdsaPrivateKey,
		FundingAmount:             r.cfg.AccountFundingAmount,
		RateLimit:                 r.cfg.RateLimit,
		EthCallOnly:               r.cfg.EthCallOnly,
		RefundRemainingFunds:      r.cfg.RefundRemainingFunds,
		CheckBalanceBeforeFunding: r.cfg.CheckBalanceBeforeFunding,
		LegacyTxMode:              r.cfg.LegacyTxMode,
		AccountsPerFundingTx:      r.cfg.AccountsPerFundingTx,
		SequentialNonceFetch:      r.cfg.SequentialNonceFetch,
		StopOnInsufficientFunds:   r.cfg.StopOnInsufficientFunds,
		Concurrency:               nonceFetchConcurrency,
		ForceGasPrice:             r.cfg.ForceGasPrice,
		ForcePriorityGasPrice:     r.cfg.ForcePriorityGasPrice,
		GasPriceMultiplier:        r.cfg.BigGasPriceMultiplier,
		ChainSupportBaseFee:       r.cfg.ChainSupportBaseFee,
		DuplicateNonceRate:        r.cfg.DuplicateNonceRate,
		ReverseNonceOrder:         r.cfg.ReverseNonceOrder,
		Seed:                      r.cfg.Seed,
	}

	var err error
	r.accountPool, err = NewAccountPool(ctx, r.client, apCfg)
	if err != nil {
		return errors.New("unable to create account pool: " + err.Error())
	}

	// Add accounts based on configuration
	if r.cfg.SendingAccountsFile != "" {
		var privateKeys []*ecdsa.PrivateKey
		privateKeys, err = util.ReadPrivateKeysFromFile(r.cfg.SendingAccountsFile)
		if err != nil {
			return errors.New("unable to read private keys from file: " + err.Error())
		}
		if len(privateKeys) == 0 {
			return errors.New("no private keys found in sending accounts file")
		}
		if len(privateKeys) > 1 && r.cfg.StartNonce > 0 {
			log.Fatal().Msg("Nonce cannot be set while using multiple sending accounts")
		}
		if len(privateKeys) == 1 {
			var nonce *uint64
			if r.cfg.StartNonce > 0 {
				nonce = &r.cfg.StartNonce
			}
			err = r.accountPool.Add(ctx, privateKeys[0], nonce)
		} else {
			err = r.accountPool.AddN(ctx, privateKeys...)
		}
		r.cfg.SendingAccountsCount = uint64(len(privateKeys))
	} else if r.cfg.SendingAccountsCount > 0 {
		if r.cfg.StartNonce > 0 {
			log.Fatal().Msg("Nonce cannot be set while using random multiple sending accounts")
		}
		err = r.accountPool.AddRandomN(ctx, r.cfg.SendingAccountsCount)
	} else {
		var nonce *uint64
		if r.cfg.StartNonce > 0 {
			nonce = &r.cfg.StartNonce
		}
		err = r.accountPool.Add(ctx, ecdsaPrivateKey, nonce)
	}
	if err != nil {
		return errors.New("unable to set account pool: " + err.Error())
	}

	// Validate reverse nonce order parameters before funding accounts or
	// sending anything, so misconfigured runs are blocked right away.
	if r.cfg.ReverseNonceOrder {
		if err := r.computeReverseTxsPerAccount(); err != nil {
			return err
		}
	}

	// Dump private keys to file if configured
	if r.cfg.DumpSendingAccountsFile != "" {
		if err := r.dumpPrivateKeys(); err != nil {
			return err
		}
	}

	// Wait for all accounts to be ready
	if !r.cfg.SequentialNonceFetch {
		// Fetch nonces in parallel, bounded by --concurrency in-flight requests
		if err := r.accountPool.FetchNoncesInParallel(ctx); err != nil {
			return errors.New("failed to fetch nonces in parallel: " + err.Error())
		}
	} else {
		// Original behavior: poll until all accounts ready
		for {
			rdy, rdyCount, accQty := r.accountPool.AllAccountsReady()
			if rdy {
				log.Info().Msg("All accounts are ready")
				break
			}
			log.Info().Int("ready", rdyCount).Int("total", accQty).Msg("Waiting for all accounts to be ready")
			time.Sleep(time.Second)
		}
	}

	// Pre-fund accounts if configured
	if r.cfg.SendingAccountsCount == 0 {
		log.Info().Msg("No sending accounts to pre-fund, skipping")
		return nil
	}
	if r.cfg.EthCallOnly {
		log.Info().Msg("Call only mode enabled, skipping pre-funding")
		return nil
	}
	if !r.cfg.PreFundSendingAccounts {
		log.Info().Msg("Pre-funding of sending accounts is disabled")
		return nil
	}
	if r.cfg.AccountFundingAmount.Cmp(new(big.Int)) == 0 {
		log.Info().Msg("Account funding amount is zero, skipping pre-funding")
		return nil
	}

	if err := r.accountPool.FundAccounts(ctx); err != nil {
		log.Error().Err(err).Msg("Unable to fund sending accounts")
	}

	return nil
}

// computeReverseTxsPerAccount computes the size of each account's descending
// nonce range for --reverse-nonce-order and stores it in the runner. The total
// number of requests (concurrency * requests) must divide evenly across the
// accounts, otherwise the per-account nonce ranges wouldn't line up and some
// queued transactions could never become pending.
func (r *Runner) computeReverseTxsPerAccount() error {
	concurrency := r.cfg.Concurrency
	requests := r.cfg.Requests

	if requests > math.MaxInt64/concurrency {
		return fmt.Errorf("--reverse-nonce-order: total requests overflow (concurrency %d * requests %d)", concurrency, requests)
	}
	totalRequests := concurrency * requests

	accountCount := int64(r.accountPool.AccountCount())
	if accountCount == 0 {
		return errors.New("--reverse-nonce-order: no sending accounts in pool")
	}
	if totalRequests%accountCount != 0 {
		return fmt.Errorf("--reverse-nonce-order: total requests (concurrency %d * requests %d = %d) must divide evenly across %d sending accounts", concurrency, requests, totalRequests, accountCount)
	}

	r.reverseTxsPerAccount = uint64(totalRequests / accountCount)

	if r.cfg.TimeLimit > 0 {
		log.Warn().Msg("--time-limit with --reverse-nonce-order: stopping early strands queued transactions that will never become pending")
	}

	log.Info().
		Int64("totalRequests", totalRequests).
		Int64("accounts", accountCount).
		Uint64("txsPerAccount", r.reverseTxsPerAccount).
		Msg("Reverse nonce order enabled")

	return nil
}

// Run executes the load test.
func (r *Runner) Run(ctx context.Context) error {
	log.Info().Msg("Starting Load Test")

	// Configure time limit
	var overallTimer *time.Timer
	if r.cfg.TimeLimit > 0 {
		overallTimer = time.NewTimer(time.Duration(r.cfg.TimeLimit) * time.Second)
		defer overallTimer.Stop()
	} else {
		overallTimer = new(time.Timer)
	}

	// Set up signal handling
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)

	// Always print a light summary of whatever samples were collected,
	// regardless of how Run exits (normal, interrupt, timeout, mainLoop error).
	// endTime is captured below, before postLoadTest, so the TPS denominator
	// reflects load-generation time, not post-test cleanup (refunds, detailed
	// summary, etc.).
	var endTime time.Time
	defer func() {
		if endTime.IsZero() {
			endTime = time.Now()
		}
		results := r.GetResults()
		if len(results) > 0 {
			LightSummary(results, results[0].RequestTime, endTime, r.rl)
		}
	}()

	errCh := make(chan error, 1)
	loadTestCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// The goroutine must always write to errCh exactly once so the drain
	// below can never deadlock. Don't gate on loadTestCtx.Done() — mainLoop
	// itself respects ctx and returns promptly when cancelled.
	go func() {
		errCh <- r.mainLoop(loadTestCtx)
	}()

	var mainLoopErr error
	mainLoopDrained := false

	// Wait for completion or interruption
	select {
	case <-overallTimer.C:
		log.Info().Msg("Time's up")
		cancel()
	case <-sigCh:
		log.Info().Msg("Interrupted, stopping load test")
		cancel()
		if r.cfg.ShouldProduceSummary {
			finalBlock, err := r.client.BlockNumber(ctx)
			if err != nil {
				log.Error().Err(err).Msg("Unable to retrieve final block number")
			} else {
				r.finalBlockNumber = finalBlock
			}
		}
	case err := <-errCh:
		mainLoopErr = err
		mainLoopDrained = true
	}

	// Drain mainLoop result if we exited the select via timeout or interrupt.
	// The spawned goroutine always writes exactly once to errCh, so this is safe.
	if !mainLoopDrained {
		mainLoopErr = <-errCh
	}
	if mainLoopErr != nil {
		log.Error().Err(mainLoopErr).Msg("Load test main loop returned an error")
	}

	// Capture endTime before postLoadTest so LightSummary's TPS reflects
	// load-generation duration, not post-test RPC work.
	endTime = time.Now()

	// Post-load-test operations use the original context (not the cancelled loadTestCtx)
	// to ensure summary/refund RPCs can complete successfully after SIGINT.
	r.postLoadTest(ctx)

	log.Info().Msg("Finished")

	// Propagate genuine mainLoop errors as a non-zero exit code via Cobra.
	// Context cancellation from SIGINT/timeout is expected and not an error.
	if mainLoopErr != nil && !errors.Is(mainLoopErr, context.Canceled) {
		return mainLoopErr
	}
	return nil
}

// postLoadTest handles post-load-test operations like summary and fund refunding.
// Note: LightSummary is printed via a deferred call in Run, not here.
func (r *Runner) postLoadTest(ctx context.Context) {
	cfg := r.cfg
	results := r.GetResults()

	// Output tracker stats. SyncTracker.Stats is a no-op on a nil tracker.
	if r.deps != nil {
		r.deps.SyncTracker.Stats()
	}
	if r.preconfTracker != nil {
		r.preconfTracker.Stats()
	}

	// Skip detailed summary and refunds in fire-and-forget or call-only modes.
	// In these modes, transactions aren't tracked or no transactions are sent,
	// making detailed summaries misleading and refunds unnecessary.
	if cfg.FireAndForget || cfg.EthCallOnly {
		return
	}

	// Output detailed summary if requested
	if cfg.ShouldProduceSummary && r.startBlockNumber > 0 && r.finalBlockNumber > 0 {
		log.Info().Msg("Generating detailed summary")
		if err := SummarizeResults(ctx, r.client, r.rpcClient, cfg, r.accountPool, results, r.startBlockNumber, r.finalBlockNumber); err != nil {
			log.Error().Err(err).Msg("Failed to generate detailed summary")
		}
	}

	// Refund remaining funds if requested
	if cfg.RefundRemainingFunds && r.accountPool != nil {
		log.Info().Msg("Refunding remaining funds")
		if err := r.accountPool.ReturnFunds(ctx); err != nil {
			log.Error().Err(err).Msg("Failed to refund remaining funds")
		}
	}
}

func (r *Runner) mainLoop(ctx context.Context) error {
	cfg := r.cfg
	log.Trace().Interface("Input Params", cfg).Msg("Params")

	maxRoutines := cfg.Concurrency
	maxRequests := cfg.Requests
	chainID := new(big.Int).SetUint64(cfg.ChainID)
	privateKey := cfg.ECDSAPrivateKey

	r.rl = rate.NewLimiter(rate.Limit(cfg.RateLimit), 1)
	if cfg.RateLimit <= 0.0 {
		r.rl = nil
	}

	rateLimitCtx, rateLimitCancel := context.WithCancel(ctx)
	defer rateLimitCancel()
	if cfg.AdaptiveRateLimit && r.rl != nil {
		go r.updateRateLimit(rateLimitCtx)
	}
	if cfg.RateLimitRampDuration > 0 && r.rl != nil {
		r.rl.SetLimit(rate.Limit(rampStartRate(cfg.RateLimit)))
		go r.rampUpRateLimit(rateLimitCtx)
	}

	tops, err := bind.NewKeyedTransactorWithChainID(privateKey, chainID)
	if err != nil {
		return errors.New("unable to create transaction signer: " + err.Error())
	}
	tops = r.configureTransactOpts(ctx, tops)
	// Reset for contract deployment
	tops.GasLimit = 0
	tops.GasPrice = nil
	tops.GasFeeCap = nil
	tops.GasTipCap = nil

	// Deploy contracts if needed
	err = r.deployContracts(ctx, tops)
	if err != nil {
		return err
	}

	// Backfill ERC20/721 addresses for RPC mode if the chain has none
	if r.deps.IndexedActivity != nil {
		if len(r.deps.IndexedActivity.ERC20Addresses) == 0 && r.deps.ERC20Address != (common.Address{}) {
			r.deps.IndexedActivity.ERC20Addresses = append(r.deps.IndexedActivity.ERC20Addresses, r.deps.ERC20Address.String())
		}
		if len(r.deps.IndexedActivity.ERC721Addresses) == 0 && r.deps.ERC721Address != (common.Address{}) {
			r.deps.IndexedActivity.ERC721Addresses = append(r.deps.IndexedActivity.ERC721Addresses, r.deps.ERC721Address.String())
		}
	}

	r.startBlockNumber, err = r.client.BlockNumber(ctx)
	if err != nil {
		return errors.New("failed to get current block number: " + err.Error())
	}

	if cfg.StartNonce <= 0 {
		err = r.accountPool.RefreshNonce(ctx, tops.From)
		if err != nil {
			return err
		}
	}

	// Initialize modes
	err = r.initModes(ctx)
	if err != nil {
		return err
	}

	// Move each account's nonce to the top of its planned range so the send
	// loop walks nonces downward. Done as late as possible so setup
	// transactions (contract deployments, nonce refresh) are reflected in the
	// per-account floor nonces.
	if cfg.ReverseNonceOrder {
		if err = r.accountPool.PrepareReverseNonces(r.reverseTxsPerAccount); err != nil {
			return fmt.Errorf("failed to prepare reverse nonce order: %w", err)
		}
	}

	// Setup max base fee monitoring
	mustCheckMaxBaseFee, maxBaseFeeCtxCancel := r.setupBaseFeeMonitoring(ctx)
	defer maxBaseFeeCtxCancel()

	// loopCtx governs only the waits that happen before a request has taken
	// a nonce (rate limiter, input reservation). Cancelling it via stopLoop
	// lets idle workers exit promptly when a mode reports that its input is
	// exhausted, while requests that already hold a nonce finish under ctx.
	loopCtx, stopLoop := context.WithCancel(ctx)
	defer stopLoop()
	var stopLogOnce, inputErrOnce sync.Once
	var inputErr error

	log.Debug().Msg("Starting main load test loop")
	var wg sync.WaitGroup
	for routineID := range maxRoutines {
		log.Trace().Int64("routineID", routineID).Msg("Starting concurrent routine")
		wg.Add(1)
		go func(routineID int64) {
			defer wg.Done()
			var startReq, endReq time.Time
			var tErr error
			var ltTxHash common.Hash
			for requestID := range maxRequests {
				if loopCtx.Err() != nil {
					return
				}
				if r.rl != nil {
					if waitErr := r.rl.Wait(loopCtx); waitErr != nil {
						if errors.Is(waitErr, context.Canceled) || errors.Is(waitErr, context.DeadlineExceeded) {
							return
						}
						log.Error().Int64("routineID", routineID).Int64("requestID", requestID).Err(waitErr).Msg("Encountered a rate limiting error")
					}
				}

				if loopCtx.Err() != nil {
					return
				}

				// Select mode for this request
				selectedMode := r.selectMode(routineID, requestID)

				// Modes fed by an external input stream reserve their input
				// here, before a nonce or gas budget is taken, so that an
				// exhausted stream never leaves a reserved nonce unsent. Once
				// a nonce is held below, the request always runs to completion.
				reqCtx := ctx
				if reserver, ok := selectedMode.(mode.InputReserver); ok {
					input, reserveErr := reserver.ReserveInput(loopCtx)
					if reserveErr != nil {
						if errors.Is(reserveErr, context.Canceled) || errors.Is(reserveErr, context.DeadlineExceeded) {
							return
						}
						stopLoop()
						if errors.Is(reserveErr, mode.ErrInputExhausted) {
							stopLogOnce.Do(func() {
								log.Info().Int64("routineID", routineID).Int64("requestID", requestID).Msg("Input exhausted, stopping load test")
							})
						} else {
							inputErrOnce.Do(func() {
								inputErr = reserveErr
								log.Error().Int64("routineID", routineID).Int64("requestID", requestID).Err(reserveErr).Msg("Input source failed, stopping load test")
							})
						}
						return
					}
					if input != nil {
						reqCtx = mode.WithInput(ctx, input)
					}
				}

				var account Account
				account, tErr = r.accountPool.Next(ctx)
				if tErr != nil {
					log.Error().Int64("routineID", routineID).Int64("requestID", requestID).Err(tErr).Msg("Unable to get next account from account pool")
					return
				}

				var sendingTops *bind.TransactOpts
				sendingTops, tErr = bind.NewKeyedTransactorWithChainID(account.PrivateKey(), chainID)
				if tErr != nil {
					log.Error().Int64("routineID", routineID).Int64("requestID", requestID).Err(tErr).Msg("Unable create transaction signer")
					return
				}
				sendingTops.Nonce = new(big.Int).SetUint64(account.Nonce())

				// Wait for base fee to drop if needed
				if mustCheckMaxBaseFee {
					waiting := false
					for r.waitBaseFeeToDrop.Load() {
						if ctx.Err() != nil {
							return
						}
						if !waiting {
							waiting = true
							log.Debug().Int64("routineID", routineID).Int64("requestID", requestID).Msg("Goroutine waiting for base fee to drop")
						}
						time.Sleep(time.Second)
					}
				}

				sendingTops = r.configureTransactOpts(ctx, sendingTops)

				// Spend gas budget if gas vault is configured
				if r.gasVault != nil && sendingTops.GasLimit > 0 {
					if budgetErr := r.gasVault.SpendOrWaitAvailableBudget(ctx, sendingTops.GasLimit); budgetErr != nil {
						log.Error().Err(budgetErr).Msg("Error waiting for gas budget")
						return
					}
				}

				// Execute the selected mode
				startReq, endReq, ltTxHash, tErr = selectedMode.Execute(reqCtx, cfg, r.deps, sendingTops)

				// Record sample if not fire-and-forget
				if !cfg.FireAndForget {
					r.RecordSample(routineID, requestID, tErr, startReq, endReq, sendingTops.Nonce.Uint64())
				}

				// Track preconf if configured
				if tErr == nil && cfg.CheckForPreconf && r.preconfTracker != nil {
					go r.preconfTracker.Track(ltTxHash)
				}

				// Wait for receipt if configured. This blocks the sending
				// goroutine; the raw receipt is trace-logged so it can be
				// audited later.
				if tErr == nil && cfg.WaitForReceipt {
					waitStart := time.Now()
					var rawReceipt json.RawMessage
					rawReceipt, tErr = util.WaitReceiptRaw(ctx, r.rpcClient, ltTxHash, util.ReceiptWaitOpts{
						MaxAttempts:  cfg.ReceiptRetryMax,
						InitialDelay: time.Duration(cfg.ReceiptRetryDelay) * time.Millisecond,
						Interval:     cfg.ReceiptPollInterval,
					})
					mode.LogReceiptTrace(ltTxHash, rawReceipt, time.Since(waitStart), tErr,
						"Transaction receipt", "Receipt wait failed")
				}

				// Handle errors
				if tErr != nil {
					log.Error().
						Int64("routineID", routineID).
						Int64("requestID", requestID).
						Err(tErr).
						Str("mode", selectedMode.Name()).
						Str("address", sendingTops.From.String()).
						Uint64("nonce", sendingTops.Nonce.Uint64()).
						Uint64("gas", sendingTops.GasLimit).
						Any("gasPrice", sendingTops.GasPrice).
						Any("gasFeeCap", sendingTops.GasFeeCap).
						Any("gasTipCap", sendingTops.GasTipCap).
						Int64("request time", endReq.Sub(startReq).Milliseconds()).
						Msg("Recorded an error while sending transaction")

					// Check for insufficient funds error and stop account if configured
					if cfg.StopOnInsufficientFunds && isInsufficientFundsError(tErr) {
						if stopErr := r.accountPool.StopAccount(sendingTops.From); stopErr != nil {
							log.Error().Err(stopErr).Msg("Failed to stop account")
						} else {
							log.Warn().
								Stringer("address", sendingTops.From).
								Msg("Stopped sending from account due to insufficient funds")
						}
						// Check if all accounts are stopped
						if r.accountPool.ActiveAccountCount() == 0 {
							log.Error().Msg("All accounts stopped due to insufficient funds")
							return
						}
					}

					// Check nonce for reuse
					if !cfg.EthCallOnly {
						r.handleNonceReuse(ctx, sendingTops, tErr)
					}
				}

				log.Trace().
					Int64("routineID", routineID).
					Int64("requestID", requestID).
					Stringer("txhash", ltTxHash).
					Any("nonce", sendingTops.Nonce).
					Str("mode", selectedMode.Name()).
					Str("sendingAddress", sendingTops.From.String()).
					Msg("Request")
			}
		}(routineID)
	}
	log.Trace().Msg("Finished starting goroutines, waiting")
	wg.Wait()
	rateLimitCancel()

	if ctx.Err() != nil {
		return nil
	}

	// Wait for all transactions to be mined (unless fire-and-forget or call-only)
	if !cfg.FireAndForget && !cfg.EthCallOnly {
		log.Debug().Msg("Waiting for remaining transactions to be completed and mined")
		r.finalBlockNumber, err = r.waitForFinalBlock(ctx)
		if err != nil {
			log.Warn().Err(err).Msg("There was an issue waiting for all transactions to be mined")
		}
	} else {
		// Capture final block number for summary
		r.finalBlockNumber, err = r.client.BlockNumber(ctx)
		if err != nil {
			log.Warn().Err(err).Msg("Failed to get final block number for summary")
		}
	}

	// A failed input source is a failed run, even though the transactions
	// that were sent are still accounted for above.
	if inputErr != nil {
		return fmt.Errorf("input source failed: %w", inputErr)
	}
	return nil
}

// parseModes converts mode strings to mode instances and populates cfg.ParsedModes.
func (r *Runner) parseModes(ctx context.Context) error {
	cfg := r.cfg

	if len(cfg.Modes) == 0 {
		return errors.New("expected at least one mode")
	}

	// Set multi-mode flag
	cfg.MultiMode = len(cfg.Modes) > 1

	// Parse mode strings to mode instances
	for _, modeName := range cfg.Modes {
		md, err := mode.Get(modeName)
		if err != nil {
			return err
		}
		r.modes = append(r.modes, md)

		// Parse to Mode enum for contract deployment decisions
		parsedMode, err := config.ParseMode(modeName)
		if err != nil {
			return err
		}
		cfg.ParsedModes = append(cfg.ParsedModes, parsedMode)
	}

	// Mode compatibility validation
	if cfg.MultiMode {
		if !config.HasUniqueModes(cfg.ParsedModes) {
			return errors.New("duplicate modes detected, check input modes for duplicates")
		}
		if config.HasMode(config.ModeRandom, cfg.ParsedModes) {
			return errors.New("random mode can't be used in combination with any other modes")
		}
		if config.HasMode(config.ModeBlob, cfg.ParsedModes) {
			return errors.New("blob mode should only be used by itself. Blob mode will take significantly longer than other transactions to finalize, and the address will be reserved, preventing other transactions from being made")
		}
		if config.HasMode(config.ModeRPC, cfg.ParsedModes) && !cfg.EthCallOnly {
			return errors.New("rpc mode must be called with eth-call-only when multiple modes are used")
		}
		if cfg.OutputRawTxOnly {
			return errors.New("raw output is not compatible with multiple modes")
		}
	} else if config.HasMode(config.ModeRPC, cfg.ParsedModes) {
		// RPC mode is read-only testing, automatically enable call-only mode
		// Validate incompatible options before auto-enabling
		if cfg.AdaptiveRateLimit {
			return errors.New("the adaptive rate limit is based on the pending transaction pool. It doesn't work with RPC mode which is read-only")
		}
		if cfg.WaitForReceipt {
			return errors.New("waiting for receipts doesn't make sense with RPC mode which is read-only")
		}
		if cfg.PreFundSendingAccounts || cfg.SendingAccountsFile != "" || cfg.SendingAccountsCount > 0 {
			return errors.New("pre-funding accounts doesn't make sense with RPC mode which is read-only")
		}
		log.Trace().Msg("Setting call only mode since we're doing RPC testing")
		cfg.EthCallOnly = true
	}
	if cfg.OutputRawTxOnly {
		if config.HasMode(config.ModeRPC, cfg.ParsedModes) {
			return errors.New("raw output is not compatible with RPC mode")
		}
		if config.HasMode(config.ModeUniswapV3, cfg.ParsedModes) {
			return errors.New("raw output is not compatible with UniswapV3 mode")
		}
	}
	if config.HasMode(config.ModeContractCall, cfg.ParsedModes) && (cfg.ContractAddress == "" || (cfg.ContractCallData == "" && !cfg.ContractCallDataStdin)) {
		return errors.New("contract-call mode requires --contract-address and one of --calldata, --calldata-file or --calldata-stdin")
	}
	if cfg.EthCallOnly && config.HasMode(config.ModeBlob, cfg.ParsedModes) {
		return errors.New("using call only with blobs doesn't make sense")
	}
	if cfg.LegacyTxMode && config.HasMode(config.ModeBlob, cfg.ParsedModes) {
		return errors.New("blob transactions require eip-1559")
	}
	// UniswapV3 mode can be used via --mode flag with defaults, or via subcommand with custom config
	// Default config is created in deployContracts if cfg.UniswapV3 is nil

	// Initialize mode-specific dependencies
	for _, parsedMode := range cfg.ParsedModes {
		switch parsedMode {
		case config.ModeRecall:
			if r.deps.RecallTransactions == nil {
				log.Info().Msg("Fetching recall transactions from recent blocks")
				txs, err := modes.GetRecallTransactions(ctx, r.client, r.rpcClient, cfg.RecallLength, cfg.BlockBatchSize)
				if err != nil {
					return errors.New("failed to fetch recall transactions: " + err.Error())
				}
				if len(txs) == 0 {
					return errors.New("we weren't able to fetch any recall transactions")
				}
				r.deps.RecallTransactions = txs
				log.Info().Int("count", len(txs)).Msg("Fetched recall transactions")
			}
		case config.ModeRPC:
			if r.deps.IndexedActivity == nil {
				log.Info().Msg("Fetching indexed activity from recent blocks")
				ia, err := modes.GetIndexedRecentActivity(ctx, r.client, r.rpcClient, cfg.RecallLength, cfg.BlockBatchSize)
				if err != nil {
					return errors.New("failed to fetch indexed activity: " + err.Error())
				}
				// Validate that the chain has enough activity for RPC mode
				if len(ia.TransactionIDs) == 0 || len(ia.Transactions) == 0 ||
					len(ia.Addresses) == 0 || len(ia.BlockIDs) == 0 ||
					ia.BlockNumber == 0 {
					return fmt.Errorf("insufficient chain activity for RPC mode: the chain must have at least some transaction history. Found %d transactions, %d addresses, %d blocks, current block number %d",
						len(ia.TransactionIDs), len(ia.Addresses), len(ia.BlockIDs), ia.BlockNumber)
				}
				r.deps.IndexedActivity = ia
				log.Info().Int("blockCount", len(ia.BlockNumbers)).Int("txCount", len(ia.TransactionIDs)).Msg("Fetched indexed activity")
			}
		}
	}

	return nil
}

func (r *Runner) initModes(ctx context.Context) error {
	for _, mode := range r.modes {
		if err := mode.Init(ctx, r.cfg, r.deps); err != nil {
			return errors.New("failed to init mode " + mode.Name() + ": " + err.Error())
		}
	}
	return nil
}

func (r *Runner) selectMode(routineID, requestID int64) mode.Runner {
	if len(r.modes) == 0 {
		return nil
	}

	// If multi-mode, cycle through modes
	if r.cfg.MultiMode && len(r.modes) > 1 {
		return r.modes[int(routineID+requestID)%len(r.modes)]
	}

	// Single mode
	return r.modes[0]
}

func (r *Runner) setupBaseFeeMonitoring(ctx context.Context) (bool, context.CancelFunc) {
	maxBaseFeeCtx, maxBaseFeeCtxCancel := context.WithCancel(ctx)
	mustCheckMaxBaseFee := r.cfg.MaxBaseFeeWei > 0

	r.waitBaseFeeToDrop.Store(false)
	if mustCheckMaxBaseFee {
		log.Info().Msg("Max base fee monitoring enabled")

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			firstRun := true
			for {
				select {
				case <-maxBaseFeeCtx.Done():
					return
				default:
					currentBaseFeeIsGreaterThanMax, currentBaseFeeWei, err := r.isCurrentBaseFeeGreaterThanMax(ctx, r.cfg.MaxBaseFeeWei)
					if err != nil {
						log.Error().Err(err).Msg("Error checking base fee during load test")
					} else {
						if currentBaseFeeIsGreaterThanMax {
							if !r.waitBaseFeeToDrop.Load() {
								log.Warn().Msgf("PAUSE: base fee %d Wei > limit %d Wei", currentBaseFeeWei.Uint64(), r.cfg.MaxBaseFeeWei)
								r.waitBaseFeeToDrop.Store(true)
							}
						} else if r.waitBaseFeeToDrop.Load() {
							log.Info().Msgf("RESUME: base fee %d Wei ≤ limit %d Wei", currentBaseFeeWei.Uint64(), r.cfg.MaxBaseFeeWei)
							r.waitBaseFeeToDrop.Store(false)
						}

						if firstRun {
							firstRun = false
							wg.Done()
						}
					}
					time.Sleep(time.Second)
				}
			}
		}()

		wg.Wait()
	}

	return mustCheckMaxBaseFee, maxBaseFeeCtxCancel
}

func (r *Runner) isCurrentBaseFeeGreaterThanMax(ctx context.Context, maxBaseFee uint64) (bool, *big.Int, error) {
	header, err := r.client.HeaderByNumber(ctx, nil)
	if errors.Is(err, context.Canceled) {
		log.Debug().Msg("Max base fee monitoring context canceled")
		return false, nil, nil
	} else if err != nil {
		log.Error().Err(err).Msg("Unable to get latest block header to check base fee")
		return false, nil, err
	}

	if header.BaseFee != nil {
		currentBaseFee := header.BaseFee
		if currentBaseFee.Cmp(new(big.Int).SetUint64(maxBaseFee)) > 0 {
			return true, currentBaseFee, nil
		}
		return false, currentBaseFee, nil
	}

	return false, nil, nil
}

// nonceTooLowRegexp matches geth-style nonce errors like
// "nonce too low: next nonce 78, tx nonce 44" and captures the next nonce
// expected by the network.
var nonceTooLowRegexp = regexp.MustCompile(`nonce too low: next nonce (\d+), tx nonce \d+`)

func (r *Runner) handleNonceReuse(ctx context.Context, tops *bind.TransactOpts, tErr error) {
	errMsg := tErr.Error()

	// Start with assumption that we can reuse the nonce
	reuseNonce := !strings.Contains(errMsg, "replacement transaction underpriced") && !strings.Contains(errMsg, "transaction underpriced") && !strings.Contains(errMsg, "nonce too low") && !strings.Contains(errMsg, "already known") && !strings.Contains(errMsg, "could not replace existing")

	// If it is an error that consumes the nonce, we can't retry it

	// If the node told us the nonce it expects next, fast-forward the account
	// to it instead of grinding through nonces one failed tx at a time. If the
	// message doesn't match, keep the default increment behavior. Skipped in
	// reverse nonce order mode, where jumping the counter forward would
	// corrupt the descending sequence.
	if match := nonceTooLowRegexp.FindStringSubmatch(errMsg); match != nil && !r.cfg.ReverseNonceOrder {
		nextNonce, parseErr := strconv.ParseUint(match[1], 10, 64)
		if parseErr == nil {
			if _, ffErr := r.accountPool.FastForwardNonce(ctx, tops.From, nextNonce); ffErr != nil {
				log.Error().
					Str("address", tops.From.String()).
					Uint64("nextNonce", nextNonce).
					Err(ffErr).
					Msg("Unable to fast-forward account nonce")
			}
		}
	}

	// If we can reuse the nonce, add it back to the account pool
	if reuseNonce {
		err := r.accountPool.AddReusableNonce(ctx, tops.From, tops.Nonce.Uint64())
		if err != nil {
			log.Error().
				Str("address", tops.From.String()).
				Uint64("nonce", tops.Nonce.Uint64()).
				Err(err).
				Msg("Unable to add reusable nonce to account pool")
		}
	}
}

// isInsufficientFundsError checks if an error is an insufficient funds error.
func isInsufficientFundsError(err error) bool {
	if err == nil {
		return false
	}
	errStr := strings.ToLower(err.Error())
	return strings.Contains(errStr, "insufficient funds") ||
		strings.Contains(errStr, "insufficient balance")
}

func (r *Runner) deployContracts(ctx context.Context, tops *bind.TransactOpts) error {
	cops := &bind.CallOpts{Context: ctx}

	// Deploy LoadTester contract if needed
	if r.cfg.LoadTestContractAddress == "" && config.AnyRequiresLoadTestContract(r.cfg.ParsedModes) {
		ltAddr, _, _, err := tester.DeployLoadTester(tops, r.client)
		if err != nil {
			return errors.New("failed to deploy load testing contract: " + err.Error())
		}
		r.deps.LoadTesterAddress = ltAddr
		ltContract, err := tester.NewLoadTester(ltAddr, r.client)
		if err != nil {
			return errors.New("unable to instantiate load tester contract: " + err.Error())
		}
		r.deps.LoadTesterContract = ltContract
		log.Debug().Stringer("ltAddr", ltAddr).Msg("Deployed load test contract")

		// Wait for contract to be mined and validated
		err = util.BlockUntilSuccessful(ctx, r.client, func() error {
			_, innerErr := ltContract.GetCallCounter(cops)
			return innerErr
		})
		if err != nil {
			return fmt.Errorf("failed waiting for load test contract to be mined: %w", err)
		}
	} else if r.cfg.LoadTestContractAddress != "" {
		ltAddr := common.HexToAddress(r.cfg.LoadTestContractAddress)
		r.deps.LoadTesterAddress = ltAddr
		ltContract, err := tester.NewLoadTester(ltAddr, r.client)
		if err != nil {
			return errors.New("unable to instantiate load tester contract: " + err.Error())
		}
		r.deps.LoadTesterContract = ltContract
	}

	// Deploy ERC20 contract if needed
	if r.cfg.ERC20Address == "" && config.AnyRequiresERC20(r.cfg.ParsedModes) {
		log.Info().Msg("Deploying ERC20 contract")
		erc20Addr, _, _, err := tokens.DeployERC20(tops, r.client)
		if err != nil {
			return errors.New("unable to deploy ERC20 contract: " + err.Error())
		}
		r.deps.ERC20Address = erc20Addr
		erc20Contract, err := tokens.NewERC20(erc20Addr, r.client)
		if err != nil {
			return errors.New("unable to instantiate ERC20 contract: " + err.Error())
		}
		r.deps.ERC20Contract = erc20Contract
		log.Info().Stringer("erc20Addr", erc20Addr).Msg("Deployed ERC20 contract")

		// Wait for contract to be mined and validate balance
		err = util.BlockUntilSuccessful(ctx, r.client, func() error {
			balance, innerErr := erc20Contract.BalanceOf(cops, *r.cfg.FromETHAddress)
			if innerErr != nil {
				return innerErr
			}
			if balance.Cmp(new(big.Int)) == 0 {
				return errors.New("ERC20 balance is zero")
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("failed waiting for ERC20 contract to be mined: %w", err)
		}
	} else if r.cfg.ERC20Address != "" {
		erc20Addr := common.HexToAddress(r.cfg.ERC20Address)
		r.deps.ERC20Address = erc20Addr
		erc20Contract, err := tokens.NewERC20(erc20Addr, r.client)
		if err != nil {
			return errors.New("unable to instantiate ERC20 contract: " + err.Error())
		}
		r.deps.ERC20Contract = erc20Contract
	}

	// Deploy ERC721 contract if needed
	if r.cfg.ERC721Address == "" && config.AnyRequiresERC721(r.cfg.ParsedModes) {
		log.Info().Msg("Deploying ERC721 contract")
		erc721Addr, _, _, err := tokens.DeployERC721(tops, r.client)
		if err != nil {
			return errors.New("unable to deploy ERC721 contract: " + err.Error())
		}
		r.deps.ERC721Address = erc721Addr
		erc721Contract, err := tokens.NewERC721(erc721Addr, r.client)
		if err != nil {
			return errors.New("unable to instantiate ERC721 contract: " + err.Error())
		}
		r.deps.ERC721Contract = erc721Contract
		log.Info().Stringer("erc721Addr", erc721Addr).Msg("Deployed ERC721 contract")

		// Wait for contract to be mined and validated
		err = util.BlockUntilSuccessful(ctx, r.client, func() error {
			_, innerErr := erc721Contract.BalanceOf(cops, *r.cfg.FromETHAddress)
			return innerErr
		})
		if err != nil {
			return fmt.Errorf("failed waiting for ERC721 contract to be mined: %w", err)
		}
	} else if r.cfg.ERC721Address != "" {
		erc721Addr := common.HexToAddress(r.cfg.ERC721Address)
		r.deps.ERC721Address = erc721Addr
		erc721Contract, err := tokens.NewERC721(erc721Addr, r.client)
		if err != nil {
			return errors.New("unable to instantiate ERC721 contract: " + err.Error())
		}
		r.deps.ERC721Contract = erc721Contract
	}

	// Initialize UniswapV3 if needed
	if config.HasMode(config.ModeUniswapV3, r.cfg.ParsedModes) {
		// Use default config if not provided (e.g., when using --mode uniswapv3 on root command)
		if r.cfg.UniswapV3 == nil {
			r.cfg.UniswapV3 = &config.UniswapV3Config{
				PoolFees:        float64(uniswapv3.StandardTier),
				SwapAmountInput: uniswapv3.SwapAmountInput.Uint64(),
			}
		}
		log.Info().Msg("Initializing UniswapV3 contracts")
		uniswapAddresses := uniswapv3.UniswapV3Addresses{
			FactoryV3:                          common.HexToAddress(r.cfg.UniswapV3.FactoryV3),
			Multicall:                          common.HexToAddress(r.cfg.UniswapV3.Multicall),
			ProxyAdmin:                         common.HexToAddress(r.cfg.UniswapV3.ProxyAdmin),
			TickLens:                           common.HexToAddress(r.cfg.UniswapV3.TickLens),
			NFTDescriptorLib:                   common.HexToAddress(r.cfg.UniswapV3.NFTDescriptorLib),
			NonfungibleTokenPositionDescriptor: common.HexToAddress(r.cfg.UniswapV3.NonfungibleTokenPositionDescriptor),
			TransparentUpgradeableProxy:        common.HexToAddress(r.cfg.UniswapV3.TransparentUpgradeableProxy),
			NonfungiblePositionManager:         common.HexToAddress(r.cfg.UniswapV3.NonfungiblePositionManager),
			Migrator:                           common.HexToAddress(r.cfg.UniswapV3.Migrator),
			Staker:                             common.HexToAddress(r.cfg.UniswapV3.Staker),
			QuoterV2:                           common.HexToAddress(r.cfg.UniswapV3.QuoterV2),
			SwapRouter02:                       common.HexToAddress(r.cfg.UniswapV3.SwapRouter),
			WETH9:                              common.HexToAddress(r.cfg.UniswapV3.WETH9),
		}

		cops := &bind.CallOpts{Context: ctx}
		initParams := uniswapv3.InitParams{
			PoolToken0Address: common.HexToAddress(r.cfg.UniswapV3.PoolToken0),
			PoolToken1Address: common.HexToAddress(r.cfg.UniswapV3.PoolToken1),
			PoolFees:          uniswapv3.PercentageToUniswapFeeTier(r.cfg.UniswapV3.PoolFees),
		}

		uniswapV3Config, poolConfig, err := uniswapv3.Init(ctx, r.client, tops, cops, uniswapAddresses, *r.cfg.FromETHAddress, initParams)
		if err != nil {
			return errors.New("failed to initialize UniswapV3: " + err.Error())
		}
		r.deps.UniswapV3Config = &uniswapV3Config
		r.deps.UniswapV3PoolConfig = &poolConfig
		log.Info().Msg("UniswapV3 initialized successfully")
	}

	return nil
}

func (r *Runner) updateRateLimit(ctx context.Context) {
	cfg := r.cfg
	ticker := time.NewTicker(time.Duration(cfg.AdaptiveCycleDuration) * time.Second)
	defer ticker.Stop()

	tryTxPool := true
	for {
		select {
		case <-ticker.C:
			var txPoolSize uint64
			var err error
			var pendingTxs uint64
			var queuedTxs uint64

			if tryTxPool {
				pendingTxs, queuedTxs, err = util.GetTxPoolStatus(r.rpcClient)
			}

			if err != nil {
				tryTxPool = false
				log.Warn().Err(err).Msg("Error getting txpool size. Falling back to latest nonce and disabling txpool check")

				pendingTxs, err = r.accountPool.NumberOfPendingTxs(ctx)
				if err != nil {
					log.Error().Err(err).Msg("Unable to get pending transactions to update rate limit")
					continue
				}
				txPoolSize = pendingTxs
			} else {
				txPoolSize = pendingTxs + queuedTxs
			}

			if txPoolSize < cfg.AdaptiveTargetSize {
				newRateLimit := rate.Limit(float64(r.rl.Limit()) + float64(cfg.AdaptiveRateLimitIncrement))
				r.rl.SetLimit(newRateLimit)
				log.Info().Float64("New Rate Limit (RPS)", float64(r.rl.Limit())).Uint64("Current Tx Pool Size", txPoolSize).Uint64("Steady State Tx Pool Size", cfg.AdaptiveTargetSize).Msg("Increased rate limit")
			} else if txPoolSize > cfg.AdaptiveTargetSize {
				r.rl.SetLimit(r.rl.Limit() / rate.Limit(cfg.AdaptiveBackoffFactor))
				log.Info().Float64("New Rate Limit (RPS)", float64(r.rl.Limit())).Uint64("Current Tx Pool Size", txPoolSize).Uint64("Steady State Tx Pool Size", cfg.AdaptiveTargetSize).Msg("Backed off rate limit")
			}
		case <-ctx.Done():
			return
		}
	}
}

// rampStartRate returns the initial rate for the ramp: 1% of the target,
// but no lower than 1 TPS and never above the target itself.
func rampStartRate(targetRate float64) float64 {
	return min(max(targetRate/100, 1), targetRate)
}

// rampUpRateLimit linearly increases the rate limit from rampStartRate to the
// full --rate-limit value over --rate-limit-ramp-duration, then exits,
// leaving the fixed rate limit in place.
func (r *Runner) rampUpRateLimit(ctx context.Context) {
	cfg := r.cfg
	targetRate := cfg.RateLimit
	startRate := rampStartRate(targetRate)

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	startTime := time.Now()
	log.Info().
		Float64("startRateLimit", startRate).
		Float64("targetRateLimit", targetRate).
		Dur("rampDuration", cfg.RateLimitRampDuration).
		Msg("Starting rate limit ramp up")

	for {
		select {
		case <-ticker.C:
			elapsed := time.Since(startTime)
			if elapsed >= cfg.RateLimitRampDuration {
				r.rl.SetLimit(rate.Limit(targetRate))
				log.Info().Float64("rateLimit", targetRate).Msg("Rate limit ramp up complete")
				return
			}
			progress := float64(elapsed) / float64(cfg.RateLimitRampDuration)
			newLimit := startRate + (targetRate-startRate)*progress
			r.rl.SetLimit(rate.Limit(newLimit))
			log.Trace().Float64("rateLimit", newLimit).Msg("Ramping up rate limit")
		case <-ctx.Done():
			return
		}
	}
}

func (r *Runner) configureTransactOpts(ctx context.Context, tops *bind.TransactOpts) *bind.TransactOpts {
	gasPrice, gasTipCap := r.getSuggestedGasPrices(ctx)
	tops.GasPrice = gasPrice

	cfg := r.cfg

	if cfg.ForceGasPrice != 0 {
		tops.GasPrice = big.NewInt(0).SetUint64(cfg.ForceGasPrice)
	}
	if cfg.ForceGasLimit != 0 {
		tops.GasLimit = cfg.ForceGasLimit
	}

	if cfg.LegacyTxMode {
		return tops
	}
	if !cfg.ChainSupportBaseFee {
		log.Fatal().Msg("EIP-1559 not activated. Please use --legacy")
	}

	tops.GasPrice = nil
	tops.GasFeeCap = gasPrice
	tops.GasTipCap = gasTipCap

	if tops.GasTipCap.Cmp(tops.GasFeeCap) == 1 {
		tops.GasTipCap = new(big.Int).Set(tops.GasFeeCap)
	}

	return tops
}

func (r *Runner) getLatestBlockNumber(ctx context.Context) uint64 {
	r.cachedLatestBlockLock.Lock()
	defer r.cachedLatestBlockLock.Unlock()
	if time.Since(r.cachedLatestBlockTime) < 1*time.Second {
		return r.cachedLatestBlockNumber
	}
	bn, err := r.client.BlockNumber(ctx)
	if err != nil {
		log.Error().Err(err).Msg("Unable to get block number while checking gas prices")
		return 0
	}
	r.cachedLatestBlockTime = time.Now()
	r.cachedLatestBlockNumber = bn
	return bn
}

func (r *Runner) biasGasPrice(price *big.Int) *big.Int {
	gasPriceFloat := new(big.Float).SetInt(price)
	gasPriceFloat.Mul(gasPriceFloat, r.cfg.BigGasPriceMultiplier)
	result := new(big.Int)
	gasPriceFloat.Int(result)
	return result
}

// cachedPrices returns the cached gas price and tip cap, substituting zero for
// either one that has not been populated yet. Every fallback path in
// getSuggestedGasPrices can be reached before the cache is first written -- an
// RPC error on the very first call does exactly that -- and callers dereference
// the result without checking, so returning nil from there panics the run.
//
// Zero-priced transactions are rejected by the node and surface as recorded
// send errors, which is the same outcome the account pool settles for and a far
// better one than a stack trace. The RPC error itself is already logged at each
// fallback site.
//
// The values are copies: they outlive the lock, every sending goroutine holds
// one at once, and handing out the cached pointers would make any in-place
// arithmetic by a caller a silent data race on shared state.
//
// The caller must hold cachedGasPriceLock.
func (r *Runner) cachedPrices() (*big.Int, *big.Int) {
	gasPrice, gasTipCap := new(big.Int), new(big.Int)
	if r.cachedGasPrice != nil {
		gasPrice.Set(r.cachedGasPrice)
	}
	if r.cachedGasTipCap != nil {
		gasTipCap.Set(r.cachedGasTipCap)
	}
	return gasPrice, gasTipCap
}

func (r *Runner) getSuggestedGasPrices(ctx context.Context) (*big.Int, *big.Int) {
	r.cachedGasPriceLock.Lock()
	defer r.cachedGasPriceLock.Unlock()

	bn := r.getLatestBlockNumber(ctx)

	// Cache is used only when gas pricer is not used
	if r.gasPricer == nil {
		if r.cachedBlockNumber != nil && bn <= *r.cachedBlockNumber {
			return r.cachedPrices()
		}
	}

	var gasPrice, gasTipCap = big.NewInt(0), big.NewInt(0)
	var pErr, tErr error
	cfg := r.cfg

	if cfg.LegacyTxMode {
		if cfg.ForceGasPrice != 0 {
			gasPrice = new(big.Int).SetUint64(cfg.ForceGasPrice)
		} else {
			var gp *uint64
			if r.gasPricer != nil {
				gp = r.gasPricer.GetGasPrice()
			}
			if gp != nil {
				gasPrice = big.NewInt(0).SetUint64(*gp)
			} else {
				if r.cachedBlockNumber != nil && bn <= *r.cachedBlockNumber {
					return r.cachedPrices()
				}
				gasPrice, pErr = r.client.SuggestGasPrice(ctx)
				if pErr == nil {
					gasPrice = r.biasGasPrice(gasPrice)
				} else {
					log.Error().Err(pErr).Msg("Unable to suggest gas price")
					return r.cachedPrices()
				}
			}
		}
	} else {
		var forcePriorityGasPrice *big.Int
		if cfg.ForcePriorityGasPrice != 0 {
			gasTipCap = new(big.Int).SetUint64(cfg.ForcePriorityGasPrice)
			forcePriorityGasPrice = gasTipCap
		} else if cfg.ChainSupportBaseFee {
			if r.cachedBlockNumber != nil && bn <= *r.cachedBlockNumber {
				_, gasTipCap = r.cachedPrices()
			} else {
				gasTipCap, tErr = r.client.SuggestGasTipCap(ctx)
				if tErr == nil {
					gasTipCap = r.biasGasPrice(gasTipCap)
				} else {
					log.Error().Err(tErr).Msg("Unable to suggest gas tip cap")
					return r.cachedPrices()
				}
			}
		} else {
			log.Fatal().Msg("Chain does not support base fee. Please set priority-gas-price flag with a value to use for gas tip cap")
		}

		if cfg.ForceGasPrice != 0 {
			gasPrice = new(big.Int).SetUint64(cfg.ForceGasPrice)
		} else if cfg.ChainSupportBaseFee {
			var gp *uint64
			if r.gasPricer != nil {
				gp = r.gasPricer.GetGasPrice()
			}
			if gp != nil {
				gasPrice = big.NewInt(0).SetUint64(*gp)
			} else {
				if r.cachedBlockNumber != nil && bn <= *r.cachedBlockNumber {
					return r.cachedPrices()
				}
				gasPrice = r.suggestMaxFeePerGas(ctx, bn, forcePriorityGasPrice)
				if gasPrice == nil {
					// suggestMaxFeePerGas already logged why. Keep the last
					// known price rather than caching a nil one.
					return r.cachedPrices()
				}
			}
		} else {
			log.Fatal().Msg("Chain does not support base fee. Please set gas-price flag with a value to use for max fee per gas")
		}
	}

	r.cachedBlockNumber = &bn
	r.cachedGasPrice = gasPrice
	r.cachedGasTipCap = gasTipCap

	// Only log when cache is used (gasPricer not active)
	if r.gasPricer == nil {
		log.Debug().
			Uint64("cachedBlockNumber", bn).
			Interface("cachedGasPrice", r.cachedGasPrice).
			Interface("cachedGasTipCap", r.cachedGasTipCap).
			Msg("Updating gas prices")
	}

	return r.cachedPrices()
}

func (r *Runner) suggestMaxFeePerGas(ctx context.Context, blockNumber uint64, forcePriorityFee *big.Int) *big.Int {
	header, err := r.client.HeaderByNumber(ctx, nil)
	if err != nil {
		log.Error().Err(err).Msg("Unable to get latest block header while checking MaxFeePerGas")
		return nil
	}

	feeHistory, err := r.client.FeeHistory(ctx, 5, nil, []float64{0.5})
	if err != nil {
		log.Error().Err(err).Msg("Unable to get fee history while checking MaxFeePerGas")
		return nil
	}

	priorityFee := forcePriorityFee
	if priorityFee == nil {
		priorityFee = feeHistory.Reward[len(feeHistory.Reward)-1][0]
	}
	baseFee := feeHistory.BaseFee[len(feeHistory.BaseFee)-1]
	maxFeePerGas := new(big.Int)
	maxFeePerGas.Mul(baseFee, big.NewInt(2))
	maxFeePerGas.Add(maxFeePerGas, priorityFee)

	// A decreasing fee is only applied once the cached price is blocksToWait
	// blocks old, to avoid following every small fluctuation. The age is
	// measured from cachedGasPriceBlock and not from cachedBlockNumber, which
	// the caller moves forward on every block, even when the price is kept.
	const blocksToWait = 5
	isDecreasing := r.cachedGasPrice != nil && maxFeePerGas.Cmp(r.cachedGasPrice) <= 0
	canDecrease := blockNumber >= r.cachedGasPriceBlock+blocksToWait
	if isDecreasing && !canDecrease {
		return r.cachedGasPrice
	}

	r.cachedGasPrice = maxFeePerGas
	r.cachedGasPriceBlock = blockNumber

	log.Trace().
		Uint64("blockNumber", header.Number.Uint64()).
		Str("priorityFee", priorityFee.String()).
		Str("baseFee", baseFee.String()).
		Str("maxFeePerGas", maxFeePerGas.String()).
		Msg("Max fee updated")

	return maxFeePerGas
}

// RecordSample records a load test sample.
func (r *Runner) RecordSample(goRoutineID, requestID int64, err error, start, end time.Time, nonce uint64) {
	s := Sample{}
	s.GoRoutineID = goRoutineID
	s.RequestID = requestID
	s.RequestTime = start
	s.WaitTime = end.Sub(start)
	s.Nonce = nonce
	if err != nil {
		s.IsError = true
	}
	r.resultsMu.Lock()
	r.results = append(r.results, s)
	r.resultsMu.Unlock()
}

// GetResults returns all recorded samples.
func (r *Runner) GetResults() []Sample {
	r.resultsMu.RLock()
	defer r.resultsMu.RUnlock()
	result := make([]Sample, len(r.results))
	copy(result, r.results)
	return result
}

// GetAccountPool returns the account pool.
func (r *Runner) GetAccountPool() *AccountPool {
	return r.accountPool
}

// dumpPrivateKeys writes the private keys of all accounts in the pool to a file.
func (r *Runner) dumpPrivateKeys() error {
	pks := r.accountPool.GetPrivateKeys()

	f, err := os.Create(r.cfg.DumpSendingAccountsFile)
	if err != nil {
		return fmt.Errorf("failed to create private keys file: %w", err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			log.Error().Err(closeErr).Msg("Failed to close private keys file")
		}
	}()

	for _, pk := range pks {
		pkStr := util.GetPrivateKeyHex(pk)
		if _, err := fmt.Fprintf(f, "%s\n", pkStr); err != nil {
			return fmt.Errorf("failed to write private key: %w", err)
		}
	}

	log.Info().
		Str("file", r.cfg.DumpSendingAccountsFile).
		Int("count", len(pks)).
		Msg("Dumped private keys to file")

	return nil
}

// Close cleans up runner resources.
func (r *Runner) Close() {
	if r.sendRPCClient != nil && r.sendRPCClient != r.rpcClient {
		r.sendRPCClient.Close()
	}
	if r.rpcClient != nil {
		r.rpcClient.Close()
	}
}

// waitForFinalBlock waits for all transactions to be mined by checking nonces.
func (r *Runner) waitForFinalBlock(ctx context.Context) (uint64, error) {
	cfg := r.cfg
	var lastBlockNumber uint64
	var err error
	const checkInterval = 5 * time.Second
	const maxRetries = 30

	// A non-positive --rate-limit means no limit, the same reading the main loop
	// applies. Constructing a limiter from it instead produced a negative
	// rate.Limit, whose tokens never replenish: the first nonce check took the
	// initial token and every later one blocked on Wait forever, so wg.Wait
	// below never returned and the run hung after sending.
	var rateLimiter *rate.Limiter
	if cfg.RateLimit > 0 {
		rateLimiter = rate.NewLimiter(rate.Limit(cfg.RateLimit), 1)
	}
	noncesToCheck := r.accountPool.Nonces(ctx, true)

	for retry := 1; retry <= maxRetries; retry++ {
		if err = ctx.Err(); err != nil {
			return lastBlockNumber, err
		}

		lastBlockNumber, err = r.client.BlockNumber(ctx)
		if err != nil {
			return 0, err
		}
		if cfg.EthCallOnly {
			return lastBlockNumber, nil
		}

		var wg sync.WaitGroup
		var remainingNoncesToCheck atomic.Int64
		noncesToCheck.Range(func(key, value any) bool {
			wg.Add(1)
			remainingNoncesToCheck.Add(1)
			address := key.(common.Address)
			expectedNonce := value.(uint64)
			go func(ctx context.Context, rl *rate.Limiter) {
				defer wg.Done()
				if rl != nil {
					if waitErr := rl.Wait(ctx); waitErr != nil {
						log.Error().Err(waitErr).Msg("Rate limiter wait error")
						return
					}
				}
				nonce, nonceErr := r.client.NonceAt(ctx, address, new(big.Int).SetUint64(lastBlockNumber))
				if nonceErr != nil {
					log.Error().Err(nonceErr).Str("address", address.String()).Msg("Unable to get nonce for account while checking for final block")
					return
				}
				logEvent := log.Debug().
					Str("address", address.String()).
					Uint64("nonce", nonce).
					Uint64("expectedNonce", expectedNonce).
					Uint64("lastBlockNumber", lastBlockNumber)
				if nonce < expectedNonce {
					logEvent.Msg("Not all transactions for account have been mined, waiting")
				} else {
					remainingNoncesToCheck.Add(-1)
					noncesToCheck.Delete(address)
				}
			}(ctx, rateLimiter)
			return true
		})
		wg.Wait()

		if remainingNoncesToCheck.Load() == 0 {
			log.Debug().Uint64("lastBlockNumber", lastBlockNumber).Msg("All transactions mined")
			return lastBlockNumber, nil
		}

		log.Debug().
			Int64("remainingNonces", remainingNoncesToCheck.Load()).
			Int("retry", retry).
			Int("maxRetries", maxRetries).
			Msg("Waiting for transactions to be mined...")

		timer := time.NewTimer(checkInterval)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return lastBlockNumber, ctx.Err()
		}
	}

	log.Error().Msg("Max retries reached waiting for transactions to be mined")
	return lastBlockNumber, fmt.Errorf("max retries reached waiting for transactions to be mined")
}

// SetModes sets the modes to be used during load testing.
func (r *Runner) SetModes(m []mode.Runner) {
	r.modes = m
}

// GetDependencies returns the mode dependencies.
func (r *Runner) GetDependencies() *mode.Dependencies {
	return r.deps
}

// GetClient returns the ethclient.
func (r *Runner) GetClient() *ethclient.Client {
	return r.client
}

// GetConfig returns the configuration.
func (r *Runner) GetConfig() *config.Config {
	return r.cfg
}

func (r *Runner) setupGasManager(ctx context.Context) error {
	if r.cfg.GasManager == nil {
		return nil
	}

	gasVault, err := r.setupGasVault(ctx)
	if err != nil {
		return err
	}
	r.gasVault = gasVault

	gasPricer, err := r.setupGasPricer()
	if err != nil {
		return err
	}
	r.gasPricer = gasPricer

	return nil
}

func (r *Runner) setupGasVault(ctx context.Context) (*gasmanager.GasVault, error) {
	log.Trace().Msg("Setting up gas limiter")
	gm := r.cfg.GasManager

	waveCfg := gasmanager.WaveConfig{
		Period:    gm.Period,
		Amplitude: gm.Amplitude,
		Target:    gm.Target,
	}

	wave, err := createWave(gm.OscillationWave, waveCfg)
	if err != nil {
		return nil, err
	}

	log.Trace().
		Str("Wave", gm.OscillationWave).
		Uint64("Period", gm.Period).
		Uint64("Amplitude", gm.Amplitude).
		Uint64("Target", gm.Target).
		Msg("Using oscillation wave")

	gasVault := gasmanager.NewGasVault()
	gasProvider := gasmanager.NewOscillatingGasProvider(r.client, gasVault, wave)
	gasProvider.Start(ctx)

	return gasVault, nil
}

func createWave(waveType string, cfg gasmanager.WaveConfig) (gasmanager.Wave, error) {
	switch waveType {
	case "flat":
		return gasmanager.NewFlatWave(cfg), nil
	case "sine":
		return gasmanager.NewSineWave(cfg), nil
	case "sawtooth":
		return gasmanager.NewSawtoothWave(cfg), nil
	case "square":
		return gasmanager.NewSquareWave(cfg), nil
	case "triangle":
		return gasmanager.NewTriangleWave(cfg), nil
	default:
		return nil, fmt.Errorf("unknown gas oscillation wave: %s", waveType)
	}
}

func (r *Runner) setupGasPricer() (*gasmanager.GasPricer, error) {
	gm := r.cfg.GasManager

	strategy, err := createPriceStrategy(gm)
	if err != nil {
		return nil, err
	}

	log.Trace().Str("Strategy", gm.PriceStrategy).Msg("Using gas price strategy")
	return gasmanager.NewGasPricer(strategy), nil
}

func createPriceStrategy(gm *config.GasManagerConfig) (gasmanager.PriceStrategy, error) {
	switch gm.PriceStrategy {
	case "fixed":
		return gasmanager.NewFixedGasPriceStrategy(gasmanager.FixedGasPriceConfig{
			GasPriceWei: gm.FixedGasPriceWei,
		}), nil
	case "estimated":
		return gasmanager.NewEstimatedGasPriceStrategy(), nil
	case "dynamic":
		return createDynamicPriceStrategy(gm)
	default:
		return nil, fmt.Errorf("unknown gas price strategy: %s", gm.PriceStrategy)
	}
}

func createDynamicPriceStrategy(gm *config.GasManagerConfig) (gasmanager.PriceStrategy, error) {
	gasPrices, err := parseDynamicGasPrices(gm.DynamicGasPricesWei)
	if err != nil {
		return nil, err
	}

	if len(gasPrices) > 0 {
		log.Trace().Any("GasPrices", gasPrices).Msg("Using custom dynamic gas prices")
	}

	return gasmanager.NewDynamicGasPriceStrategy(gasmanager.DynamicGasPriceConfig{
		GasPrices: gasPrices,
		Variation: gm.DynamicGasPricesVariation,
	})
}

func parseDynamicGasPrices(pricesStr string) ([]uint64, error) {
	if pricesStr == "" {
		return nil, nil
	}

	parts := strings.Split(pricesStr, ",")
	prices := make([]uint64, 0, len(parts))
	for _, part := range parts {
		price, err := strconv.ParseUint(strings.TrimSpace(part), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid gas price in dynamic gas prices list: %s", part)
		}
		prices = append(prices, price)
	}
	return prices, nil
}

// Run is a convenience function that creates a runner, initializes it, and runs the load test.
// This allows both the main loadtest command and subcommands to use the same entry point.
func Run(ctx context.Context, cfg *config.Config) error {
	runner, err := NewRunner(cfg)
	if err != nil {
		return err
	}
	defer runner.Close()

	if err := runner.Init(ctx); err != nil {
		return err
	}

	return runner.Run(ctx)
}
