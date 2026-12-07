package fund

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/0xPolygon/polygon-cli/bindings/funder"
	"github.com/0xPolygon/polygon-cli/hdwallet"
	"github.com/0xPolygon/polygon-cli/util"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/rs/zerolog/log"
	"golang.org/x/time/rate"
)

// runFunding deploys or instantiates a `Funder` contract to bulk fund randomly generated wallets.
// Wallets' addresses and private keys are saved to a file.
func runFunding(ctx context.Context) error {
	log.Info().Msg("Starting bulk funding wallets")
	log.Trace().Interface("params", params).Msg("Input parameters")
	startTime := time.Now()

	// Set up the environment.
	c, err := dialRpc(ctx)
	if err != nil {
		return err
	}

	var privateKey *ecdsa.PrivateKey
	var chainID *big.Int
	privateKey, chainID, err = initializeParams(ctx, c)
	if err != nil {
		return err
	}

	var tops *bind.TransactOpts
	tops, err = bind.NewKeyedTransactorWithChainID(privateKey, chainID)
	if err != nil {
		log.Error().Err(err).Msg("Unable create transaction signer")
		return err
	}
	if err = applyGasPriceOverrides(ctx, c, tops); err != nil {
		return err
	}

	var addresses []common.Address
	var privateKeys []*ecdsa.PrivateKey

	if len(params.KeyFile) > 0 { // get addresses from key-file
		addresses, privateKeys, err = getAddressesAndKeysFromKeyFile(params.KeyFile)
	} else if len(params.Seed) > 0 { // get addresses from seed
		addresses, privateKeys, err = getAddressesAndKeysFromSeed(params.Seed, int(params.WalletsNumber))
	} else { // get addresses from private key
		addresses, privateKeys, err = getAddressesAndKeysFromPrivateKey()
	}
	// check errors after getting addresses
	if err != nil {
		return err
	}

	// Save private and public keys to a file if we have private keys.
	if len(privateKeys) > 0 {
		go func() {
			if err = saveToFile(params.OutputFile, privateKeys); err != nil {
				log.Error().Err(err).Msg("Unable to save keys to file")
				panic(err)
			}
			log.Info().Str("fileName", params.OutputFile).Msg("Wallets' address(es) and private key(s) saved to file")
		}()
	}

	// Fund wallets.
	log.Debug().Msg("Checking if multicall3 is supported")
	multicall3Addr := resolveMulticall3(ctx, c, tops, params.Multicall3Address)
	if multicall3Addr != nil {
		log.Info().
			Stringer("address", multicall3Addr).
			Msg("multicall3 is supported and will be used to fund wallets")
		err = fundWalletsWithMulticall3(ctx, c, tops, addresses, multicall3Addr)
	} else {
		log.Info().Msg("Multicall3 is not supported, will use funder contract to fund wallets")
		err = fundWalletsWithFunder(ctx, c, tops, privateKey, addresses, privateKeys)
	}
	if err != nil {
		return err
	}

	log.Info().Msg("Wallet(s) funded! 💸")

	log.Info().Msgf("Total execution time: %s", time.Since(startTime))
	return nil
}

// resolveMulticall3 returns the multicall3 contract to fund wallets with, or
// nil when there is none. A contract at customAddress is used when there is
// one. Otherwise the canonical address is checked and, if it is empty too,
// multicall3 is deployed.
func resolveMulticall3(ctx context.Context, c *ethclient.Client, tops *bind.TransactOpts, customAddress string) *common.Address {
	if len(customAddress) > 0 {
		addr := common.HexToAddress(customAddress)
		if addr == (common.Address{}) {
			log.Warn().
				Str("address", customAddress).
				Msg("invalid multicall3 address provided, will try to detect or deploy multicall3")
		} else {
			// The provided address is only looked up. A deployment is left to
			// the canonical lookup below, so that a wrong address never
			// deploys a second multicall3 on a chain that already has one.
			if found, _ := util.IsMulticall3Supported(ctx, c, false, nil, &addr); found != nil {
				return found
			}
			log.Warn().
				Stringer("address", addr).
				Msg("no multicall3 contract found at the provided address, will try to detect or deploy multicall3")
		}
	}

	multicall3Addr, _ := util.IsMulticall3Supported(ctx, c, true, tops, nil)
	return multicall3Addr
}

func getAddressesAndKeysFromKeyFile(keyFilePath string) ([]common.Address, []*ecdsa.PrivateKey, error) {
	if len(keyFilePath) == 0 {
		return nil, nil, errors.New("the key file path is empty")
	}

	log.Trace().
		Str("keyFilePath", keyFilePath).
		Msg("getting addresses from key file")

	privateKeys, iErr := util.ReadPrivateKeysFromFile(keyFilePath)
	if iErr != nil {
		log.Error().
			Err(iErr).
			Msg("Unable to read private keys from key file")
		return nil, nil, fmt.Errorf("unable to read private keys from key file. %w", iErr)
	}
	addresses := make([]common.Address, len(privateKeys))
	for i, privateKey := range privateKeys {
		addresses[i] = util.GetAddress(context.Background(), privateKey)
		log.Trace().
			Interface("address", addresses[i]).
			Str("privateKey", hex.EncodeToString(crypto.FromECDSA(privateKey))).
			Msg("New wallet derived from key file")
	}
	log.Info().Int("count", len(addresses)).Msg("Wallet(s) derived from key file")
	return addresses, privateKeys, nil
}

func getAddressesAndKeysFromPrivateKey() ([]common.Address, []*ecdsa.PrivateKey, error) {
	// Derive or generate a set of wallets.
	var addresses []common.Address
	var privateKeys []*ecdsa.PrivateKey
	var err error
	if len(params.WalletAddresses) > 0 {
		log.Info().Msg("Using addresses provided by the user")
		addresses = make([]common.Address, len(params.WalletAddresses))
		for i, address := range params.WalletAddresses {
			addresses[i] = common.HexToAddress(address)
		}
		// No private keys available when using provided addresses
		privateKeys = nil
	} else if params.UseHDDerivation {
		log.Info().Msg("Deriving wallets from the default mnemonic")
		addresses, privateKeys, err = deriveHDWalletsWithKeys(int(params.WalletsNumber))
	} else {
		log.Info().Msg("Generating random wallets")
		addresses, privateKeys, err = generateWalletsWithKeys(int(params.WalletsNumber))
	}
	if err != nil {
		return nil, nil, err
	}
	return addresses, privateKeys, nil
}

// dialRpc dials the Ethereum RPC server and return an Ethereum client.
func dialRpc(ctx context.Context) (*ethclient.Client, error) {
	rpc, err := rpc.DialContext(ctx, params.RPCURL)
	if err != nil {
		log.Error().Err(err).Msg("Unable to dial")
		return nil, err
	}
	defer rpc.Close()

	rpc.SetHeader("Accept-Encoding", "identity")
	return ethclient.NewClient(rpc), nil
}

// Initialize parameters.
// chainSupportsEIP1559 reports whether the chain supports EIP-1559 dynamic fee
// transactions, caching the result of the first lookup.
var chainSupportsEIP1559Cache *bool

func chainSupportsEIP1559(ctx context.Context, c *ethclient.Client) (bool, error) {
	if chainSupportsEIP1559Cache != nil {
		return *chainSupportsEIP1559Cache, nil
	}
	header, err := c.HeaderByNumber(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("unable to fetch latest block header: %w", err)
	}
	supported := header.BaseFee != nil
	chainSupportsEIP1559Cache = &supported
	return supported, nil
}

// applyGasPriceOverrides applies the --gas-price and --priority-gas-price flag
// values to the given transactor. On EIP-1559 chains, --gas-price sets the max
// fee per gas and --priority-gas-price sets the gas tip cap; on legacy chains,
// --gas-price sets the gas price and --priority-gas-price is ignored. Fields
// without a corresponding flag are left nil so the client suggests them.
func applyGasPriceOverrides(ctx context.Context, c *ethclient.Client, tops *bind.TransactOpts) error {
	if params.GasPrice == 0 && params.PriorityGasPrice == 0 {
		return nil
	}
	supportsEIP1559, err := chainSupportsEIP1559(ctx, c)
	if err != nil {
		return err
	}
	if supportsEIP1559 {
		if params.GasPrice != 0 {
			tops.GasFeeCap = new(big.Int).SetUint64(params.GasPrice)
		}
		if params.PriorityGasPrice != 0 {
			tops.GasTipCap = new(big.Int).SetUint64(params.PriorityGasPrice)
		}
		return nil
	}
	if params.PriorityGasPrice != 0 {
		log.Warn().Msg("Chain does not support EIP-1559, ignoring --priority-gas-price")
	}
	if params.GasPrice != 0 {
		tops.GasPrice = new(big.Int).SetUint64(params.GasPrice)
	}
	return nil
}

func initializeParams(ctx context.Context, c *ethclient.Client) (*ecdsa.PrivateKey, *big.Int, error) {
	// Parse the private key.
	trimmedHexPrivateKey := strings.TrimPrefix(params.PrivateKey, "0x")
	privateKey, err := crypto.HexToECDSA(trimmedHexPrivateKey)
	if err != nil {
		log.Error().Err(err).Msg("Unable to process the private key")
		return nil, nil, err
	}

	// Get the chaind id.
	var chainID *big.Int
	chainID, err = c.ChainID(ctx)
	if err != nil {
		log.Error().Err(err).Msg("Unable to fetch chain ID")
		return nil, nil, err
	}
	log.Trace().Uint64("chainID", chainID.Uint64()).Msg("Detected chain ID")
	return privateKey, chainID, nil
}

// deployOrInstantiateFunderContract deploys or instantiates a Funder contract.
// If the pre-deployed address is specified, the contract will not be deployed.
func deployOrInstantiateFunderContract(ctx context.Context, c *ethclient.Client, tops *bind.TransactOpts, privateKey *ecdsa.PrivateKey, numAddresses int) (*funder.Funder, error) {
	// Deploy the contract if no pre-deployed address flag is provided.
	var contractAddress common.Address
	var err error
	if params.FunderAddress == "" {
		// Deploy the Funder contract.
		// Note: `fundingAmountInWei` represents the amount the Funder contract will send to each newly generated wallets.
		fundingAmountInWei := params.FundingAmountInWei
		contractAddress, _, _, err = funder.DeployFunder(tops, c, fundingAmountInWei)
		if err != nil {
			log.Error().Err(err).Msg("Unable to deploy Funder contract")
			return nil, err
		}
		log.Debug().Interface("address", contractAddress).Msg("Funder contract deployed")

		// Fund the Funder contract.
		// Calculate the total amount needed to fund the contract based on the number of addresses.
		// Note: `funderContractBalanceInWei` represents the initial balance of the Funder contract.
		// The contract needs initial funds to be able to fund wallets.
		funderContractBalanceInWei := new(big.Int).Mul(fundingAmountInWei, big.NewInt(int64(numAddresses)))
		var gasPrice *big.Int
		if params.GasPrice != 0 {
			gasPrice = new(big.Int).SetUint64(params.GasPrice)
		}
		if err = util.SendTx(ctx, c, privateKey, &contractAddress, funderContractBalanceInWei, gasPrice, nil, uint64(30000)); err != nil {
			return nil, err
		}
	} else {
		// Use the pre-deployed address.
		contractAddress = common.HexToAddress(params.FunderAddress)
	}

	// Instantiate the contract.
	contract, err := funder.NewFunder(contractAddress, c)
	if err != nil {
		log.Error().Err(err).Msg("Unable to instantiate Funder contract")
		return nil, err
	}
	return contract, nil
}

// deriveHDWalletsWithKeys generates and exports a specified number of HD wallet addresses and their private keys.
func deriveHDWalletsWithKeys(n int) ([]common.Address, []*ecdsa.PrivateKey, error) {
	wallet, err := hdwallet.NewPolyWallet(defaultMnemonic, defaultPassword)
	if err != nil {
		return nil, nil, err
	}

	var derivedWallets *hdwallet.PolyWalletExport
	derivedWallets, err = wallet.ExportHDAddresses(n)
	if err != nil {
		return nil, nil, err
	}

	addresses := make([]common.Address, n)
	privateKeys := make([]*ecdsa.PrivateKey, n)
	for i, wallet := range derivedWallets.Addresses {
		addresses[i] = common.HexToAddress(wallet.ETHAddress)
		// Parse the private key
		trimmedHexPrivateKey := strings.TrimPrefix(wallet.HexPrivateKey, "0x")
		privateKey, err := crypto.HexToECDSA(trimmedHexPrivateKey)
		if err != nil {
			return nil, nil, fmt.Errorf("unable to parse private key for wallet %d: %w", i, err)
		}
		privateKeys[i] = privateKey
		log.Trace().Interface("address", addresses[i]).Str("privateKey", wallet.HexPrivateKey).Str("path", wallet.Path).Msg("New wallet derived")
	}
	log.Info().Int("count", n).Msg("Wallet(s) derived")
	return addresses, privateKeys, nil
}

// generateWalletsWithKeys generates a specified number of Ethereum wallets with random private keys.
// It returns a slice of common.Address representing the Ethereum addresses and their corresponding private keys.
func generateWalletsWithKeys(n int) ([]common.Address, []*ecdsa.PrivateKey, error) {
	// Generate private keys.
	privateKeys := make([]*ecdsa.PrivateKey, n)
	addresses := make([]common.Address, n)
	for i := range n {
		pk, err := crypto.GenerateKey()
		if err != nil {
			log.Error().Err(err).Msg("Error generating key")
			return nil, nil, err
		}
		privateKeys[i] = pk
		addresses[i] = crypto.PubkeyToAddress(pk.PublicKey)
		log.Trace().Interface("address", addresses[i]).Str("privateKey", hex.EncodeToString(crypto.FromECDSA(pk))).Msg("New wallet generated")
	}
	log.Info().Int("count", n).Msg("Wallet(s) generated")

	return addresses, privateKeys, nil
}

// saveToFile serializes wallet data into the specified JSON format and writes it to the designated file.
func saveToFile(fileName string, privateKeys []*ecdsa.PrivateKey) error {
	type wallet struct {
		Address    string `json:"Address"`
		PrivateKey string `json:"PrivateKey"`
	}

	// Populate the struct with addresses and private keys.
	data := make([]wallet, len(privateKeys))
	for i, privateKey := range privateKeys {
		address := crypto.PubkeyToAddress(privateKey.PublicKey)
		data[i] = wallet{
			Address:    address.String(),
			PrivateKey: hex.EncodeToString(crypto.FromECDSA(privateKey)),
		}
	}

	// Save data to file.
	jsonData, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	if err = os.WriteFile(fileName, jsonData, 0644); err != nil {
		return err
	}
	return nil
}

// fundWallets funds multiple wallets using the provided Funder contract.
func fundWallets(tops *bind.TransactOpts, contract *funder.Funder, wallets []common.Address) error {
	// Fund wallets.
	switch len(wallets) {
	case 0:
		return errors.New("no wallet to fund")
	case 1:
		// Fund a single account.
		if _, err := contract.Fund(tops, wallets[0]); err != nil {
			log.Error().Err(err).Msg("Unable to fund wallet")
			return err
		}
	default:
		// Fund multiple wallets in bulk.
		if _, err := contract.BulkFund(tops, wallets); err != nil {
			log.Error().Err(err).Msg("Unable to bulk fund wallets")
			return err
		}
	}
	return nil
}

func fundWalletsWithFunder(ctx context.Context, c *ethclient.Client, tops *bind.TransactOpts, privateKey *ecdsa.PrivateKey, addresses []common.Address, privateKeys []*ecdsa.PrivateKey) error {
	var err error
	// If ERC20 mode is enabled, fund with tokens instead of ETH
	if params.TokenAddress != "" {
		log.Info().Str("tokenAddress", params.TokenAddress).Msg("Starting ERC20 token funding (ETH funding disabled)")
		if err = fundWalletsWithERC20(ctx, c, tops, addresses, privateKeys); err != nil {
			return err
		}
		log.Info().Msg("Wallet(s) funded with ERC20 tokens! 🪙")
	} else {
		// Deploy or instantiate the Funder contract.
		var contract *funder.Funder
		contract, err = deployOrInstantiateFunderContract(ctx, c, tops, privateKey, len(addresses))
		if err != nil {
			return err
		}
		if err = fundWallets(tops, contract, addresses); err != nil {
			return err
		}
	}
	return nil
}

const (
	// maxFundingTxSendAttempts is the number of times a single multicall3
	// funding transaction is sent before its nonce is treated as a gap.
	maxFundingTxSendAttempts = 3
	// fundingTxSendBackoff is the base delay between send attempts. The delay
	// grows linearly with the attempt number.
	fundingTxSendBackoff = time.Second
)

// fundingBatch is a group of wallets funded by a single multicall3
// transaction. Nonces are assigned to all batches before any of them is sent,
// so batches can be broadcast concurrently without racing each other on the
// funder's pending nonce.
type fundingBatch struct {
	index    int
	nonce    uint64
	accounts []common.Address
	tx       *types.Transaction
	err      error
}

// splitIntoBatches groups wallets into batches of at most batchSize accounts,
// skipping the funder address. Batch order follows wallet order.
func splitIntoBatches(wallets []common.Address, funder common.Address, batchSize uint64) []*fundingBatch {
	if batchSize == 0 {
		return nil
	}
	var batches []*fundingBatch
	var accs []common.Address
	flush := func() {
		if len(accs) == 0 {
			return
		}
		batches = append(batches, &fundingBatch{index: len(batches), accounts: accs})
		accs = nil
	}
	for _, wallet := range wallets {
		if wallet == funder {
			continue
		}
		accs = append(accs, wallet)
		if uint64(len(accs)) == batchSize {
			flush()
		}
	}
	flush()
	return batches
}

// firstFailedBatch returns the index of the lowest-nonce batch whose send
// failed, or -1 if every batch was sent.
func firstFailedBatch(batches []*fundingBatch) int {
	for _, b := range batches {
		if b.err != nil {
			return b.index
		}
	}
	return -1
}

// summarizeSendFailures builds the error returned when at least one batch
// could not be sent. It lists every failed batch and, because nonces were
// preassigned, warns about the higher-nonce transactions that were sent but
// cannot be mined until the gap is filled.
func summarizeSendFailures(batches []*fundingBatch, firstFailed int) error {
	var errs []error
	unfunded := 0
	stranded := 0
	for _, b := range batches {
		if b.err != nil {
			unfunded += len(b.accounts)
			errs = append(errs, fmt.Errorf("batch %d (nonce %d, %d accounts) was not sent: %w", b.index+1, b.nonce, len(b.accounts), b.err))
			continue
		}
		if b.index > firstFailed {
			stranded++
		}
	}
	msg := fmt.Sprintf("%d of %d funding transactions were not sent, %d accounts were not funded", len(errs), len(batches), unfunded)
	if stranded > 0 {
		msg += fmt.Sprintf("; %d transaction(s) with nonces above %d were sent but will stay pending until the nonce gap is filled, run `polycli fix-nonce-gap` for the funding account to recover them",
			stranded, batches[firstFailed].nonce)
	}
	return errors.Join(append([]error{errors.New(msg)}, errs...)...)
}

// sendFundingBatch broadcasts the multicall3 transaction for a batch using its
// preassigned nonce, retrying with backoff on failure.
func sendFundingBatch(ctx context.Context, c *ethclient.Client, tops *bind.TransactOpts, b *fundingBatch, totalBatches int, tokenAddress *common.Address, multicall3Addr *common.Address, rl *rate.Limiter) (*types.Transaction, error) {
	// Each batch needs its own copy: the nonce differs per batch and the
	// multicall3 helpers mutate tops.Value.
	topsCopy := *tops
	topsCopy.Nonce = new(big.Int).SetUint64(b.nonce)

	var lastErr error
	for attempt := 1; attempt <= maxFundingTxSendAttempts; attempt++ {
		if rl != nil {
			if err := rl.Wait(ctx); err != nil {
				return nil, err
			}
		}

		var tx *types.Transaction
		var err error
		if tokenAddress != nil {
			tx, err = util.Multicall3FundAccountsWithERC20Token(c, &topsCopy, b.accounts, *tokenAddress, params.TokenAmount, multicall3Addr)
		} else {
			tx, err = util.Multicall3FundAccountsWithNativeToken(c, &topsCopy, b.accounts, params.FundingAmountInWei, multicall3Addr)
		}
		if err == nil {
			log.Info().
				Stringer("txHash", tx.Hash()).
				Int("batch", b.index+1).
				Int("of", totalBatches).
				Uint64("nonce", b.nonce).
				Int("accounts", len(b.accounts)).
				Msg("multicall3 transaction to fund accounts sent")
			return tx, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
		if attempt < maxFundingTxSendAttempts {
			delay := fundingTxSendBackoff * time.Duration(attempt)
			log.Warn().Err(err).
				Int("batch", b.index+1).
				Uint64("nonce", b.nonce).
				Int("attempt", attempt).
				Dur("retryIn", delay).
				Msg("failed to send multicall3 transaction to fund accounts, retrying")
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			}
		}
	}
	return nil, fmt.Errorf("failed after %d attempts: %w", maxFundingTxSendAttempts, lastErr)
}

func fundWalletsWithMulticall3(ctx context.Context, c *ethclient.Client, tops *bind.TransactOpts, wallets []common.Address, multicall3Addr *common.Address) error {
	log.Debug().
		Msg("funding wallets with multicall3")

	accsToFundPerTx, err := util.Multicall3MaxAccountsToFundPerTx(ctx, c)
	if err != nil {
		log.Warn().Err(err).
			Uint64("fallback", params.AccountsPerFundingTx).
			Msg("failed to get multicall3 max accounts to fund per tx, falling back to flag value")
		accsToFundPerTx = params.AccountsPerFundingTx
	}
	if params.AccountsPerFundingTx > 0 && params.AccountsPerFundingTx < accsToFundPerTx {
		accsToFundPerTx = params.AccountsPerFundingTx
	}
	if accsToFundPerTx == 0 {
		return errors.New("number of accounts to fund per transaction must be greater than zero")
	}
	log.Debug().Uint64("accsToFundPerTx", accsToFundPerTx).Msg("Multicall3 max accounts to fund per tx")

	batches := splitIntoBatches(wallets, tops.From, accsToFundPerTx)
	if len(batches) == 0 {
		return errors.New("no wallet to fund")
	}
	totalAccounts := 0
	for _, b := range batches {
		totalAccounts += len(b.accounts)
	}

	rl := rate.NewLimiter(rate.Limit(params.RateLimit), 1)
	if params.RateLimit <= 0.0 {
		rl = nil
	}

	// In ERC20 mode a single approval covers every batch, so the per-batch
	// transactions only need one nonce each and never wait on their own
	// approval to be mined.
	var tokenAddress *common.Address
	if params.TokenAddress != "" {
		addr := common.HexToAddress(params.TokenAddress)
		tokenAddress = &addr
		totalAmount := new(big.Int).Mul(params.TokenAmount, big.NewInt(int64(totalAccounts)))
		if rl != nil {
			if err = rl.Wait(ctx); err != nil {
				return err
			}
		}
		var approveTx *types.Transaction
		approveTx, err = util.Multicall3ApproveERC20Token(ctx, c, tops, addr, totalAmount, multicall3Addr)
		if err != nil {
			return fmt.Errorf("failed to approve multicall3 to spend ERC20 tokens: %w", err)
		}
		log.Info().
			Stringer("txHash", approveTx.Hash()).
			Str("totalAmount", totalAmount.String()).
			Msg("multicall3 approved to spend ERC20 tokens on behalf of the funding account")
	}

	// Read the funder's pending nonce once and hand each batch its own nonce.
	// Letting every goroutine ask the node for the pending nonce races: two
	// batches read the same value and the second broadcast is rejected as an
	// underpriced replacement, or worse, silently replaces the first.
	startNonce, err := c.PendingNonceAt(ctx, tops.From)
	if err != nil {
		return fmt.Errorf("failed to get pending nonce for %s: %w", tops.From, err)
	}
	for _, b := range batches {
		b.nonce = startNonce + uint64(b.index)
	}
	log.Info().
		Int("batches", len(batches)).
		Int("accounts", totalAccounts).
		Uint64("firstNonce", startNonce).
		Uint64("lastNonce", batches[len(batches)-1].nonce).
		Msg("sending multicall3 funding transactions")

	var wg sync.WaitGroup
	for _, b := range batches {
		wg.Add(1)
		go func(b *fundingBatch) {
			defer wg.Done()
			b.tx, b.err = sendFundingBatch(ctx, c, tops, b, len(batches), tokenAddress, multicall3Addr, rl)
			if b.err != nil {
				log.Error().Err(b.err).
					Int("batch", b.index+1).
					Uint64("nonce", b.nonce).
					Msg("Failed to send multicall3 transaction to fund accounts")
			}
		}(b)
	}
	wg.Wait()

	// Transactions below the first failed nonce can still be mined, so confirm
	// those before reporting. Anything above the gap stays pending.
	firstFailed := firstFailedBatch(batches)
	confirmable := batches
	if firstFailed >= 0 {
		confirmable = batches[:firstFailed]
	} else {
		log.Info().Msg("All funding transactions sent, waiting for confirmation")
	}

	for _, b := range confirmable {
		if rl != nil {
			if err = rl.Wait(ctx); err != nil {
				return err
			}
		}

		r, err := util.WaitReceipt(ctx, c, b.tx.Hash())
		if err != nil {
			log.Error().Err(err).Msg("Failed to wait for transaction to fund accounts with multicall3")
			return err
		}
		if r == nil || r.Status != types.ReceiptStatusSuccessful {
			errMsg := fmt.Sprintf("transaction to fund accounts with multicall3 failed, receipt is nil or status is not successful, txHash: %s", b.tx.Hash().String())
			log.Error().Msg(errMsg)
			return errors.New(errMsg)
		}
		log.Info().
			Stringer("txHash", b.tx.Hash()).
			Int("batch", b.index+1).
			Int("of", len(batches)).
			Msg("transaction confirmed")
	}

	if firstFailed >= 0 {
		return summarizeSendFailures(batches, firstFailed)
	}
	return nil
}

func getAddressesAndKeysFromSeed(seed string, numWallets int) ([]common.Address, []*ecdsa.PrivateKey, error) {
	if len(seed) == 0 {
		return nil, nil, errors.New("the seed string is empty")
	}
	if numWallets <= 0 {
		return nil, nil, errors.New("number of wallets must be greater than 0")
	}

	log.Info().
		Str("seed", seed).
		Int("numWallets", numWallets).
		Msg("Generating wallets from seed")

	addresses := make([]common.Address, numWallets)
	privateKeys := make([]*ecdsa.PrivateKey, numWallets)

	for i := range numWallets {
		// Create a deterministic string by combining seed with index and current date
		// Format: seed_index_YYYYMMDD (e.g., "ephemeral_test_0_20241010")
		currentDate := time.Now().Format("20060102") // YYYYMMDD format
		seedWithIndex := fmt.Sprintf("%s_%d_%s", seed, i, currentDate)

		// Generate SHA256 hash of the seed+index+date
		hash := sha256.Sum256([]byte(seedWithIndex))
		hashHex := hex.EncodeToString(hash[:])

		// Create private key from hash
		privateKey, err := crypto.HexToECDSA(hashHex)
		if err != nil {
			return nil, nil, fmt.Errorf("unable to create private key from seed for wallet %d: %w", i, err)
		}

		privateKeys[i] = privateKey
		addresses[i] = crypto.PubkeyToAddress(privateKey.PublicKey)

		log.Trace().
			Interface("address", addresses[i]).
			Str("privateKey", hashHex).
			Str("seedWithIndex", seedWithIndex).
			Msg("New wallet generated from seed")
	}

	log.Info().Int("count", numWallets).Msg("Wallet(s) generated from seed")
	return addresses, privateKeys, nil
}

// fundWalletsWithERC20 funds multiple wallets with ERC20 tokens by minting directly to each wallet and optionally approving a spender.
func fundWalletsWithERC20(ctx context.Context, c *ethclient.Client, tops *bind.TransactOpts, wallets []common.Address, walletsPrivateKeys []*ecdsa.PrivateKey) error {
	if len(wallets) == 0 {
		return errors.New("no wallet to fund with ERC20 tokens")
	}

	// Get the token contract instance
	tokenAddress := common.HexToAddress(params.TokenAddress)

	log.Info().Int("wallets", len(wallets)).Str("amountPerWallet", params.TokenAmount.String()).Msg("Minting tokens directly to each wallet")

	// Create ABI for mint(address, uint256) function since the generated binding has wrong signature
	mintABI, err := abi.JSON(strings.NewReader(`[{"type":"function","name":"mint","inputs":[{"name":"to","type":"address"},{"name":"amount","type":"uint256"}],"outputs":[],"stateMutability":"nonpayable"}]`))
	if err != nil {
		log.Error().Err(err).Msg("Unable to parse mint ABI")
		return err
	}

	// Create bound contract with the correct ABI
	mintContract := bind.NewBoundContract(tokenAddress, mintABI, c, c, c)

	// Mint tokens directly to each wallet
	for i, wallet := range wallets {
		log.Debug().Int("wallet", i+1).Int("total", len(wallets)).Str("address", wallet.String()).Str("amount", params.TokenAmount.String()).Msg("Minting tokens directly to wallet")

		// Call mint(address, uint256) function directly
		_, err = mintContract.Transact(tops, "mint", wallet, params.TokenAmount)
		if err != nil {
			log.Error().Err(err).Str("wallet", wallet.String()).Msg("Unable to mint ERC20 tokens directly to wallet")
			return err
		}
	}

	log.Info().Int("count", len(wallets)).Str("amount", params.TokenAmount.String()).Msg("Successfully minted tokens to all wallets")

	// If approve spender is specified, approve tokens from each wallet
	if params.ApproveSpender != "" && len(walletsPrivateKeys) > 0 {
		if err := approveSpenderForWallets(ctx, c, tokenAddress, wallets, walletsPrivateKeys); err != nil {
			return err
		}
	}

	return nil
}

func approveSpenderForWallets(ctx context.Context, c *ethclient.Client, tokenAddress common.Address, wallets []common.Address, walletsPrivateKeys []*ecdsa.PrivateKey) error {
	spenderAddress := common.HexToAddress(params.ApproveSpender)
	log.Info().Str("spender", spenderAddress.String()).Str("amount", params.ApproveAmount.String()).Msg("Starting bulk approve for all wallets")

	// Create ABI for approve(address, uint256) function
	approveABI, err := abi.JSON(strings.NewReader(`[{"type":"function","name":"approve","inputs":[{"name":"spender","type":"address"},{"name":"amount","type":"uint256"}],"outputs":[{"name":"","type":"bool"}],"stateMutability":"nonpayable"}]`))
	if err != nil {
		log.Error().Err(err).Msg("Unable to parse approve ABI")
		return err
	}

	chainID, err := c.ChainID(ctx)
	if err != nil {
		log.Error().Err(err).Msg("Unable to get chain ID for approve transactions")
		return err
	}

	approveContract := bind.NewBoundContract(tokenAddress, approveABI, c, c, c)

	for i, walletPrivateKey := range walletsPrivateKeys {
		if i >= len(wallets) {
			break
		}

		wallet := wallets[i]
		log.Debug().Int("wallet", i+1).Int("total", len(wallets)).Str("address", wallet.String()).Str("spender", spenderAddress.String()).Str("amount", params.ApproveAmount.String()).Msg("Approving spender from wallet")

		walletTops, err := bind.NewKeyedTransactorWithChainID(walletPrivateKey, chainID)
		if err != nil {
			log.Error().Err(err).Str("wallet", wallet.String()).Msg("Unable to create transaction signer for wallet")
			return err
		}
		if err = applyGasPriceOverrides(ctx, c, walletTops); err != nil {
			return err
		}

		_, err = approveContract.Transact(walletTops, "approve", spenderAddress, params.ApproveAmount)
		if err != nil {
			log.Error().Err(err).Str("wallet", wallet.String()).Str("spender", spenderAddress.String()).Msg("Unable to approve spender from wallet")
			return err
		}
	}

	log.Info().Int("count", len(wallets)).Str("spender", spenderAddress.String()).Str("amount", params.ApproveAmount.String()).Msg("Successfully approved spender for all wallets")
	return nil
}
