package p2p

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/forkid"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// Fork schedules as bor v2.13.0-beta3 computes them, with Salvador scheduled
// on mainnet and active on Amoy.
var (
	mainnetGenesis = common.HexToHash("0xa9c28ce2141b56c474f1dc504bee9b01eb1bd7d1a507580d5519d4437a97de1b")
	mainnetForks   = []uint64{3395000, 14750000, 23850000, 50523000, 54876000, 73440256, 98803800}
	amoyGenesis    = common.HexToHash("0x7202b2b53c5a0836e773e319d18922cc756dd67432f9a1f65352b61f4406c697")
	amoyForks      = []uint64{73100, 5423600, 22765056, 54483500}
)

func TestForkScheduleMatchesPolygonForkIDs(t *testing.T) {
	mainnet := NewForkSchedule(mainnetGenesis, mainnetForks, nil)
	amoy := NewForkSchedule(amoyGenesis, amoyForks, nil)

	tests := []struct {
		name     string
		schedule ForkSchedule
		head     uint64
		want     forkid.ID
	}{
		{"mainnet before Salvador", mainnet, 98803799, forkid.ID{Hash: [4]byte{0x22, 0xd5, 0x23, 0xb2}, Next: 98803800}},
		{"mainnet after Salvador", mainnet, 98803800, forkid.ID{Hash: [4]byte{0xa1, 0x9b, 0x27, 0xae}}},
		{"amoy before Salvador", amoy, 54483499, forkid.ID{Hash: [4]byte{0x8b, 0x7e, 0x41, 0x75}, Next: 54483500}},
		{"amoy after Salvador", amoy, 54483500, forkid.ID{Hash: [4]byte{0xdb, 0xfe, 0x07, 0x1c}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.schedule.ID(tt.head, 0); got != tt.want {
				t.Errorf("ID(%d) = %x next %d, want %x next %d", tt.head, got.Hash, got.Next, tt.want.Hash, tt.want.Next)
			}
		})
	}

	for _, hash := range [][4]byte{{0x22, 0xd5, 0x23, 0xb2}, {0xa1, 0x9b, 0x27, 0xae}} {
		if !mainnet.Knows(hash) {
			t.Errorf("mainnet schedule does not know %x", hash)
		}
	}
	if mainnet.Knows([4]byte{0xdb, 0xfe, 0x07, 0x1c}) {
		t.Error("mainnet schedule knows an Amoy fork ID")
	}
}

func TestForkScheduleNormalizesForks(t *testing.T) {
	want := NewForkSchedule(amoyGenesis, amoyForks, nil)
	got := NewForkSchedule(amoyGenesis, []uint64{54483500, 0, 73100, 22765056, 5423600, 73100}, nil)
	if got.String() != want.String() {
		t.Errorf("unsorted forks with duplicates and 0 give %s, want %s", got, want)
	}
}

func TestForkScheduleTimeForks(t *testing.T) {
	schedule := NewForkSchedule(amoyGenesis, []uint64{10}, []uint64{2000})
	if got := schedule.ID(5, 1000); got.Next != 10 {
		t.Errorf("before the block fork, next = %d, want 10", got.Next)
	}
	if got := schedule.ID(20, 1000); got.Next != 2000 {
		t.Errorf("between the forks, next = %d, want 2000", got.Next)
	}
	final := schedule.ID(20, 3000)
	if final.Next != 0 || !schedule.Knows(final.Hash) {
		t.Errorf("after both forks, got %x next %d", final.Hash, final.Next)
	}
}

func TestStaticForkSchedule(t *testing.T) {
	hash := [4]byte{0x22, 0xd5, 0x23, 0xb2}
	schedule := StaticForkSchedule(hash)
	if got := schedule.ID(1<<40, 1<<40); got != (forkid.ID{Hash: hash}) {
		t.Errorf("static schedule advertises %x next %d", got.Hash, got.Next)
	}
	if !schedule.Knows(hash) || schedule.Knows([4]byte{0xa1, 0x9b, 0x27, 0xae}) {
		t.Error("static schedule should know exactly its own hash")
	}
}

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

// TestScheduleIDsPassTheEIP2124Filter checks the fork IDs a sensor advertises
// against go-ethereum's EIP-2124 filter, on a chain with one fork. Whatever the
// sensor's own head, an upgraded node on either side of the fork accepts it.
func TestScheduleIDsPassTheEIP2124Filter(t *testing.T) {
	genesis := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(0)})
	config := &params.ChainConfig{ChainID: big.NewInt(1), HomesteadBlock: big.NewInt(testForkBlock)}
	schedule := NewForkSchedule(genesis.Hash(), []uint64{testForkBlock}, nil)

	for _, nodeHead := range []uint64{testForkBlock - 1, testForkBlock + 1} {
		node := &testChain{config: config, genesis: genesis, head: nodeHead}
		if want := forkid.NewIDWithChain(node); schedule.ID(nodeHead, 0) != want {
			t.Fatalf("schedule ID at %d differs from go-ethereum's %v", nodeHead, want)
		}
		filter := forkid.NewFilter(node)
		for _, sensorHead := range []uint64{testForkBlock - 1, testForkBlock + 1} {
			if err := filter(schedule.ID(sensorHead, 0)); err != nil {
				t.Errorf("node at %d rejected the sensor at %d: %v", nodeHead, sensorHead, err)
			}
		}
	}

	stale := forkid.ID{Hash: schedule.ID(testForkBlock-1, 0).Hash}
	after := &testChain{config: config, genesis: genesis, head: testForkBlock + 1}
	if err := forkid.NewFilter(after)(stale); err == nil {
		t.Error("node after the fork accepted the pre-fork hash with no next fork")
	}
}
