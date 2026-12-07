package loadtest

import (
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xPolygon/polygon-cli/loadtest/config"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
)

// fakeFeeChain is a JSON-RPC endpoint whose latest block and base fee can be
// changed between calls.
type fakeFeeChain struct {
	mu       sync.Mutex
	baseFee  uint64
	blockNum uint64

	feeHistoryCalls atomic.Int32
}

func (f *fakeFeeChain) set(baseFee, blockNum uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.baseFee, f.blockNum = baseFee, blockNum
}

func (f *fakeFeeChain) handle(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
			ID     int    `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		f.mu.Lock()
		baseFee, blockNum := f.baseFee, f.blockNum
		f.mu.Unlock()

		var result any
		switch req.Method {
		case "eth_blockNumber":
			result = hexutil.EncodeUint64(blockNum)
		case "eth_getBlockByNumber":
			// Only the fields the decoder requires, all zero but the number
			// and the base fee.
			zeroHash := common.Hash{}.Hex()
			result = map[string]any{
				"number":           hexutil.EncodeUint64(blockNum),
				"baseFeePerGas":    hexutil.EncodeUint64(baseFee),
				"parentHash":       zeroHash,
				"sha3Uncles":       zeroHash,
				"stateRoot":        zeroHash,
				"transactionsRoot": zeroHash,
				"receiptsRoot":     zeroHash,
				"mixHash":          zeroHash,
				"miner":            "0x0000000000000000000000000000000000000000",
				"difficulty":       "0x0",
				"extraData":        "0x",
				"gasLimit":         "0x0",
				"gasUsed":          "0x0",
				"timestamp":        "0x0",
				"nonce":            "0x0000000000000000",
				"logsBloom":        hexutil.Encode(make([]byte, types.BloomByteLength)),
			}
		case "eth_feeHistory":
			f.feeHistoryCalls.Add(1)
			result = map[string]any{
				"baseFeePerGas": []string{hexutil.EncodeUint64(baseFee), hexutil.EncodeUint64(baseFee)},
				"reward":        [][]string{{hexutil.EncodeUint64(10)}},
			}
		default:
			result = "0x0"
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}); err != nil {
			t.Errorf("failed to write rpc response: %v", err)
		}
	}
}

func TestRunnerGasPriceDecrease(t *testing.T) {
	chain := &fakeFeeChain{}
	chain.set(100, 1000)

	ts := httptest.NewServer(chain.handle(t))
	defer ts.Close()

	client, err := ethclient.Dial(ts.URL)
	if err != nil {
		t.Fatalf("failed to dial fake rpc: %v", err)
	}
	defer client.Close()

	r := &Runner{
		cfg: &config.Config{
			ChainSupportBaseFee:   true,
			BigGasPriceMultiplier: big.NewFloat(1.0),
		},
		client: client,
	}
	ctx := t.Context()

	// maxFeePerGas = 2 * baseFee + priority fee.
	gp, _ := r.getSuggestedGasPrices(ctx)
	if gp == nil || gp.Int64() != 210 {
		t.Fatalf("initial price = %v, want 210", gp)
	}

	// A second call at the same block is served from the cache.
	calls := chain.feeHistoryCalls.Load()
	r.getSuggestedGasPrices(ctx)
	if chain.feeHistoryCalls.Load() != calls {
		t.Errorf("fee history fetched again at the same block")
	}

	// advance moves the chain to the given block with the given base fee and
	// returns the price suggested there.
	advance := func(baseFee, blockNum uint64) *big.Int {
		chain.set(baseFee, blockNum)
		r.cachedLatestBlockTime = time.Time{} // expire the latest block cache
		gp, _ := r.getSuggestedGasPrices(ctx)
		return gp
	}

	// A falling base fee is held back for blocksToWait blocks, so that the
	// price does not follow every fluctuation...
	for blockNum := uint64(1001); blockNum < 1005; blockNum++ {
		if gp := advance(50, blockNum); gp == nil || gp.Int64() != 210 {
			t.Fatalf("price at block %d = %v, want 210 (decrease held back)", blockNum, gp)
		}
	}
	// ...and then applied. This is what failed on main, where the price never
	// went down.
	if gp := advance(50, 1005); gp == nil || gp.Int64() != 110 {
		t.Fatalf("price at block 1005 = %v, want 110", gp)
	}

	// An increase is applied at once.
	if gp := advance(100, 1006); gp == nil || gp.Int64() != 210 {
		t.Errorf("price after base fee rise = %v, want 210", gp)
	}
}
