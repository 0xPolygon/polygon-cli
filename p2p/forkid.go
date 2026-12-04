package p2p

import (
	"encoding/binary"
	"encoding/hex"
	"hash/crc32"
	"slices"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/forkid"
)

// ForkSchedule computes EIP-2124 fork IDs from a genesis hash and the
// activation points of every fork since genesis, the same way a node does from
// its chain config. A sensor using one advertises the fork ID for its current
// head, so it moves to a new fork ID when the head passes a fork, and accepts a
// peer on any fork ID in the schedule. Peers that never upgraded past a fork are
// still accepted, since they can carry transactions.
type ForkSchedule struct {
	blocks []uint64
	times  []uint64

	// sums[i] is the fork ID hash after the first i forks: the block forks in
	// order, then the time forks.
	sums [][4]byte
}

// NewForkSchedule returns the schedule for a chain with the given genesis hash
// and fork activation blocks and timestamps. Like a node, it sorts each list,
// drops duplicates, and drops block forks at 0, which are part of the genesis
// rules. Time forks at or before genesis must be left out by the caller.
func NewForkSchedule(genesis common.Hash, blocks, times []uint64) ForkSchedule {
	blocks = normalizeForks(blocks)
	if len(blocks) > 0 && blocks[0] == 0 {
		blocks = blocks[1:]
	}
	times = normalizeForks(times)

	hash := crc32.ChecksumIEEE(genesis.Bytes())
	sums := [][4]byte{checksumToBytes(hash)}
	for _, fork := range slices.Concat(blocks, times) {
		hash = checksumUpdate(hash, fork)
		sums = append(sums, checksumToBytes(hash))
	}

	return ForkSchedule{blocks: blocks, times: times, sums: sums}
}

// StaticForkSchedule returns a schedule that only knows one fork ID hash. It
// advertises that hash with no next fork and accepts only peers on it, which is
// how the sensor behaves with --fork-id alone.
func StaticForkSchedule(hash [4]byte) ForkSchedule {
	return ForkSchedule{sums: [][4]byte{hash}}
}

// ID returns the fork ID for a chain whose head is at the given block number and
// timestamp.
func (s ForkSchedule) ID(head, time uint64) forkid.ID {
	passed := 0
	for _, fork := range s.blocks {
		if fork > head {
			return forkid.ID{Hash: s.sums[passed], Next: fork}
		}
		passed++
	}
	for _, fork := range s.times {
		if fork > time {
			return forkid.ID{Hash: s.sums[passed], Next: fork}
		}
		passed++
	}
	return forkid.ID{Hash: s.sums[passed]}
}

// Knows reports whether hash is the fork ID hash at some point in the schedule.
func (s ForkSchedule) Knows(hash [4]byte) bool {
	return slices.Contains(s.sums, hash)
}

// String lists the schedule's fork ID hashes, oldest first.
func (s ForkSchedule) String() string {
	hashes := make([]string, len(s.sums))
	for i, sum := range s.sums {
		hashes[i] = hex.EncodeToString(sum[:])
	}
	return strings.Join(hashes, ",")
}

func normalizeForks(forks []uint64) []uint64 {
	forks = slices.Clone(forks)
	slices.Sort(forks)
	return slices.Compact(forks)
}

func checksumUpdate(hash uint32, fork uint64) uint32 {
	var blob [8]byte
	binary.BigEndian.PutUint64(blob[:], fork)
	return crc32.Update(hash, crc32.IEEETable, blob[:])
}

func checksumToBytes(hash uint32) [4]byte {
	var blob [4]byte
	binary.BigEndian.PutUint32(blob[:], hash)
	return blob
}
