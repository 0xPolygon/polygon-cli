package p2p

import (
	"fmt"

	"github.com/ethereum/go-ethereum/core/forkid"
)

// forkTimestampThreshold separates block numbers from timestamps in a fork
// ID's Next field, as go-ethereum's filter does: a Next above it is a fork
// timestamp.
const forkTimestampThreshold = 1438269973

// passedNextFork applies the part of EIP-2124's filter (rule 1a) that the
// sensor can check without a chain config: a peer on the sensor's fork ID
// whose head is at or past the sensor's next fork passed that fork without
// activating it, so its chain has diverged. head is the peer's latest block,
// which only eth/69 peers report; nil skips the check, as does a next fork
// given as a timestamp.
func passedNextFork(local, remote forkid.ID, head *uint64) error {
	if head == nil || remote.Hash != local.Hash || local.Next == 0 || local.Next > forkTimestampThreshold {
		return nil
	}
	if *head >= local.Next {
		return fmt.Errorf("peer on fork ID %x is at block %d, past the next fork at %d without activating it", remote.Hash, *head, local.Next)
	}
	return nil
}

// nextForkDiffers reports whether a peer on the sensor's fork ID expects a
// different next fork, which means --fork-next is wrong, or unset for a fork
// that upgraded nodes have scheduled.
func nextForkDiffers(local, remote forkid.ID) bool {
	return remote.Hash == local.Hash && remote.Next != 0 && remote.Next != local.Next
}
