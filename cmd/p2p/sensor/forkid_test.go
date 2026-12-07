package sensor

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/core/forkid"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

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

// TestForkNextKeepsTheSensorCompatible checks the fork ID a sensor advertises
// with --fork-id set to the fork ID before a fork and --fork-next set to that
// fork, against go-ethereum's EIP-2124 filter, which nodes run on every peer's
// fork ID in the handshake.
func TestForkNextKeepsTheSensorCompatible(t *testing.T) {
	const fork, laterFork = 100, 200
	genesis := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(0)})
	noForks := &params.ChainConfig{ChainID: big.NewInt(1)}
	oneFork := &params.ChainConfig{ChainID: big.NewInt(1), HomesteadBlock: big.NewInt(fork)}
	twoForks := &params.ChainConfig{ChainID: big.NewInt(1), HomesteadBlock: big.NewInt(fork), EIP150Block: big.NewInt(laterFork)}

	before := forkid.NewID(oneFork, genesis, fork-1, 0)
	sensor, err := advertisedForkID(sensorParams{ForkID: before.Hash[:], ForkNext: fork})
	if err != nil {
		t.Fatal(err)
	}
	if sensor != before {
		t.Fatalf("an upgraded node before the fork advertises %v, want %v", before, sensor)
	}

	tests := []struct {
		name   string
		config *params.ChainConfig
		head   uint64
		accept bool
	}{
		{"upgraded node before the fork", oneFork, fork - 1, true},
		{"upgraded node after the fork", oneFork, fork + 1, true},
		{"upgraded node after a later fork", twoForks, laterFork + 1, true},
		{"node that never upgraded, stuck before the fork", noForks, fork - 1, true},
		{"node that never upgraded and went past the fork", noForks, fork + 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := forkid.NewFilter(&testChain{config: tt.config, genesis: genesis, head: tt.head})(sensor)
			if (err == nil) != tt.accept {
				t.Errorf("filter error = %v, want accept = %v", err, tt.accept)
			}
		})
	}

	stale := forkid.ID{Hash: before.Hash}
	if err := forkid.NewFilter(&testChain{config: oneFork, genesis: genesis, head: fork + 1})(stale); err == nil {
		t.Error("without --fork-next, an upgraded node after the fork accepted the sensor")
	}
}

func TestAdvertisedForkIDNeedsFourBytes(t *testing.T) {
	if _, err := advertisedForkID(sensorParams{ForkID: []byte{0xab, 0xcd}}); err == nil {
		t.Error("a 2 byte fork ID was accepted")
	}
}
