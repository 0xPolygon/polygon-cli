package fund

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/0xPolygon/polygon-cli/util"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
)

// addr turns a small int into a distinct, non-zero address.
func addr(i int) common.Address {
	var out common.Address
	out[0] = 0xaa
	out[18] = byte(i >> 8)
	out[19] = byte(i)
	return out
}

func makeWallets(n int) []common.Address {
	wallets := make([]common.Address, n)
	for i := range wallets {
		wallets[i] = addr(i + 1)
	}
	return wallets
}

func TestSplitIntoBatches(t *testing.T) {
	funder := common.HexToAddress("0xfeed")

	tests := []struct {
		name      string
		wallets   []common.Address
		batchSize uint64
		wantSizes []int
	}{
		{name: "empty", wallets: nil, batchSize: 4, wantSizes: nil},
		{name: "zero batch size", wallets: makeWallets(3), batchSize: 0, wantSizes: nil},
		{name: "exact multiple", wallets: makeWallets(8), batchSize: 4, wantSizes: []int{4, 4}},
		{name: "remainder", wallets: makeWallets(9), batchSize: 4, wantSizes: []int{4, 4, 1}},
		{name: "smaller than batch", wallets: makeWallets(2), batchSize: 4, wantSizes: []int{2}},
		{
			name:      "funder skipped in the middle",
			wallets:   append(append(makeWallets(4), funder), makeWallets(4)...),
			batchSize: 4,
			wantSizes: []int{4, 4},
		},
		{name: "only funder", wallets: []common.Address{funder}, batchSize: 4, wantSizes: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			batches := splitIntoBatches(tt.wallets, funder, tt.batchSize)
			if len(batches) != len(tt.wantSizes) {
				t.Fatalf("got %d batches, want %d", len(batches), len(tt.wantSizes))
			}
			for i, b := range batches {
				if b.index != i {
					t.Errorf("batch %d has index %d", i, b.index)
				}
				if len(b.accounts) != tt.wantSizes[i] {
					t.Errorf("batch %d has %d accounts, want %d", i, len(b.accounts), tt.wantSizes[i])
				}
				for _, a := range b.accounts {
					if a == funder {
						t.Errorf("batch %d contains the funder address", i)
					}
				}
			}
		})
	}
}

func TestSplitIntoBatchesPreservesOrder(t *testing.T) {
	wallets := makeWallets(7)
	batches := splitIntoBatches(wallets, common.HexToAddress("0xfeed"), 3)
	var got []common.Address
	for _, b := range batches {
		got = append(got, b.accounts...)
	}
	if len(got) != len(wallets) {
		t.Fatalf("got %d accounts, want %d", len(got), len(wallets))
	}
	for i := range wallets {
		if got[i] != wallets[i] {
			t.Fatalf("account %d is %s, want %s", i, got[i], wallets[i])
		}
	}
}

func TestFirstFailedBatch(t *testing.T) {
	batches := splitIntoBatches(makeWallets(12), common.HexToAddress("0xfeed"), 4)
	if got := firstFailedBatch(batches); got != -1 {
		t.Fatalf("no failures: got %d, want -1", got)
	}
	batches[2].err = errors.New("boom")
	batches[1].err = errors.New("boom")
	if got := firstFailedBatch(batches); got != 1 {
		t.Fatalf("got %d, want 1", got)
	}
}

func TestSummarizeSendFailures(t *testing.T) {
	batches := splitIntoBatches(makeWallets(10), common.HexToAddress("0xfeed"), 4)
	for _, b := range batches {
		b.nonce = 100 + uint64(b.index)
	}
	sendErr := errors.New("replacement transaction underpriced")
	batches[1].err = sendErr

	err := summarizeSendFailures(batches, firstFailedBatch(batches))
	if err == nil {
		t.Fatal("expected an error")
	}
	if !errors.Is(err, sendErr) {
		t.Errorf("summary does not wrap the send error: %v", err)
	}
	msg := err.Error()
	for _, want := range []string{
		"1 of 3 funding transactions were not sent",
		"4 accounts were not funded",
		"1 transaction(s) with nonces above 101",
		"fix-nonce-gap",
		"batch 2 (nonce 101, 4 accounts)",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("summary missing %q:\n%s", want, msg)
		}
	}
}

func TestSummarizeSendFailuresLastBatchNoStranded(t *testing.T) {
	batches := splitIntoBatches(makeWallets(10), common.HexToAddress("0xfeed"), 4)
	batches[2].err = errors.New("boom")

	msg := summarizeSendFailures(batches, firstFailedBatch(batches)).Error()
	if strings.Contains(msg, "stay pending") {
		t.Errorf("no batches were sent above the gap, but summary mentions stranded txs:\n%s", msg)
	}
	if !strings.Contains(msg, "2 accounts were not funded") {
		t.Errorf("summary has wrong unfunded count:\n%s", msg)
	}
}

// multicall3RPC is a fake JSON-RPC endpoint that answers as a multicall3
// contract at the deployed addresses and records every other request.
type multicall3RPC struct {
	t        *testing.T
	deployed []common.Address

	mu         sync.Mutex
	unexpected []string
}

func (s *multicall3RPC) unexpectedMethods() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unexpected
}

func (s *multicall3RPC) handle(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     json.RawMessage   `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	result := "0x"
	switch {
	case req.Method == "eth_getCode" && len(req.Params) > 0:
		var address common.Address
		if err := json.Unmarshal(req.Params[0], &address); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if slices.Contains(s.deployed, address) {
			result = "0x00"
		}
	case req.Method == "eth_call" && len(req.Params) > 0:
		var call struct {
			To common.Address `json:"to"`
		}
		if err := json.Unmarshal(req.Params[0], &call); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if slices.Contains(s.deployed, call.To) {
			// getBlockNumber() returns a uint256.
			result = hexutil.Encode(common.LeftPadBytes([]byte{1}, 32))
		}
	default:
		s.mu.Lock()
		s.unexpected = append(s.unexpected, req.Method)
		s.mu.Unlock()
		http.Error(w, "unexpected method "+req.Method, http.StatusBadRequest)
		return
	}

	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": req.ID, "result": result,
	})
	if err != nil {
		s.t.Errorf("failed to marshal rpc response: %v", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if _, werr := w.Write(payload); werr != nil {
		s.t.Errorf("failed to write rpc response: %v", werr)
	}
}

func newMulticall3RPC(t *testing.T, s *multicall3RPC) *ethclient.Client {
	t.Helper()
	s.t = t
	server := httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(server.Close)

	client, err := ethclient.DialContext(t.Context(), server.URL)
	if err != nil {
		t.Fatalf("failed to dial fake rpc: %v", err)
	}
	t.Cleanup(client.Close)
	return client
}

func TestResolveMulticall3(t *testing.T) {
	canonical := common.HexToAddress(util.Multicall3SCAddr)
	custom := addr(1)

	tests := []struct {
		name          string
		customAddress string
		deployed      []common.Address
		want          *common.Address
	}{
		{
			name:     "no address provided",
			deployed: []common.Address{canonical, custom},
			want:     &canonical,
		},
		{
			name:          "provided address is used",
			customAddress: custom.Hex(),
			deployed:      []common.Address{canonical, custom},
			want:          &custom,
		},
		{
			name:          "provided address is used without a canonical deployment",
			customAddress: custom.Hex(),
			deployed:      []common.Address{custom},
			want:          &custom,
		},
		{
			name:          "provided address has no contract",
			customAddress: custom.Hex(),
			deployed:      []common.Address{canonical},
			want:          &canonical,
		},
		{
			name:          "provided address is invalid",
			customAddress: "not-an-address",
			deployed:      []common.Address{canonical},
			want:          &canonical,
		},
		{
			name:          "no multicall3 anywhere",
			customAddress: custom.Hex(),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &multicall3RPC{deployed: tc.deployed}
			c := newMulticall3RPC(t, s)

			// Without a transactor nothing can be deployed, so this only
			// exercises which addresses are looked up.
			got := resolveMulticall3(t.Context(), c, nil, tc.customAddress)

			switch {
			case tc.want == nil && got != nil:
				t.Errorf("got %s, want no multicall3", got)
			case tc.want != nil && got == nil:
				t.Errorf("got no multicall3, want %s", tc.want)
			case tc.want != nil && *got != *tc.want:
				t.Errorf("got %s, want %s", got, tc.want)
			}
			if unexpected := s.unexpectedMethods(); len(unexpected) > 0 {
				t.Errorf("unexpected rpc calls: %v", unexpected)
			}
		})
	}
}
