package p2p

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/core/forkid"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

const testForkBlock = 100

type testChain struct {
	config  *params.ChainConfig
	genesis *types.Block
	head    uint64
}

func (c *testChain) Config() *params.ChainConfig { return c.config }
func (c *testChain) Genesis() *types.Block       { return c.genesis }
func (c *testChain) CurrentHeader() *types.Header {
	return &types.Header{Number: new(big.Int).SetUint64(c.head)}
}

func newTestChain(head uint64) *testChain {
	return &testChain{
		config:  &params.ChainConfig{ChainID: big.NewInt(1), HomesteadBlock: big.NewInt(testForkBlock)},
		genesis: types.NewBlockWithHeader(&types.Header{Number: big.NewInt(0)}),
		head:    head,
	}
}

// TestNextForkIDCrossesTheFork checks the fork ID the sensor advertises with
// --next-fork-block against an EIP-2124 peer on either side of that fork.
func TestNextForkIDCrossesTheFork(t *testing.T) {
	before := newTestChain(testForkBlock - 1)
	after := newTestChain(testForkBlock + 1)

	current := forkid.NewIDWithChain(before)
	if current.Next != testForkBlock {
		t.Fatalf("pre-fork ID next = %d, want %d", current.Next, testForkBlock)
	}
	next := forkid.NewIDWithChain(after)
	if next.Hash == current.Hash {
		t.Fatal("the fork did not change the fork ID hash")
	}

	advertised := forkid.ID{Hash: current.Hash, Next: testForkBlock}
	if err := forkid.NewFilter(before)(advertised); err != nil {
		t.Errorf("peer before the fork rejected the advertised ID: %v", err)
	}
	if err := forkid.NewFilter(after)(advertised); err != nil {
		t.Errorf("peer after the fork rejected the advertised ID: %v", err)
	}

	stale := forkid.ID{Hash: current.Hash}
	if err := forkid.NewFilter(after)(stale); err == nil {
		t.Error("peer after the fork accepted the pre-fork ID without a next fork")
	}

	opts := EthProtocolOptions{ForkID: advertised, NextForkHash: &next.Hash}
	if !opts.acceptsForkHash(current.Hash) || !opts.acceptsForkHash(next.Hash) {
		t.Error("sensor rejected a peer on the current or the next fork")
	}
	if opts.acceptsForkHash([4]byte{1, 2, 3, 4}) {
		t.Error("sensor accepted a peer on an unknown fork")
	}
	if (EthProtocolOptions{ForkID: advertised}).acceptsForkHash(next.Hash) {
		t.Error("sensor accepted the next fork's hash without --next-fork-id")
	}
}
