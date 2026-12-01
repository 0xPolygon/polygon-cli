package database

import (
	"context"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"

	"github.com/0xPolygon/polygon-cli/p2p/bortx"
)

// BlockAnnouncement is an announced block hash with its height, as carried by eth
// NewBlockHashes. ClickHouse keys observations by block number and needs the
// height; hash-keyed backends ignore it.
//
// p2p.NewBlockHashesPacket is a slice of this type, so a decoded packet reaches
// WriteBlockEvents with no copy or conversion.
type BlockAnnouncement struct {
	Hash   common.Hash
	Number uint64
}

// Hashes drops the heights, for backends that only store hashes.
func Hashes(anns []BlockAnnouncement) []common.Hash {
	hashes := make([]common.Hash, 0, len(anns))
	for _, ann := range anns {
		hashes = append(hashes, ann.Hash)
	}
	return hashes
}

// PeerMessageKey identifies one message type in one direction on a peer
// connection. Direction is "received" or "sent"; Name is the eth message name
// (e.g. NewBlockHashes, GetBlockHeaders) or Unknown(0xNN) for codes the sensor
// doesn't recognise.
type PeerMessageKey struct {
	Direction string
	Name      string
}

// MessageCounts is the traffic for one PeerMessageKey over a window. Messages
// counts items as the handlers see them (e.g. hashes in an announcement,
// headers in a response); Packets counts wire messages; Bytes is the sum of
// their payload sizes.
type MessageCounts struct {
	Messages uint64
	Packets  uint64
	Bytes    uint64
}

// PeerMessageWindow is the traffic exchanged with one peer between Start and
// End. Consecutive windows for a connection are contiguous and don't overlap;
// a window with no traffic has no counts.
type PeerMessageWindow struct {
	Start  time.Time
	End    time.Time
	Counts map[PeerMessageKey]MessageCounts
}

// Who ended a peer session.
const (
	// SessionInitiatorSensor: the sensor's protocol handler returned an error,
	// e.g. a failed status exchange or a message it rejected.
	SessionInitiatorSensor = "sensor"
	// SessionInitiatorPeer: the peer sent a devp2p disconnect with a reason.
	SessionInitiatorPeer = "peer"
	// SessionInitiatorNetwork: the connection closed or timed out without a
	// disconnect message, so either side may have caused it.
	SessionInitiatorNetwork = "network"
)

// PeerSession is one eth protocol connection with a peer, from the start of the
// protocol to the disconnect.
type PeerSession struct {
	NodeID         string
	Name           string
	URL            string
	Inbound        bool
	EthVersion     uint
	ConnectedAt    time.Time
	DisconnectedAt time.Time
	Initiator      string
	Reason         string
}

// SensorInfo identifies the running sensor. NodeID and URL are its own devp2p
// identity, the same form peer rows use for remote peers, so consumers can tell
// a sensor apart from the peers it connects to, including other sensors.
type SensorInfo struct {
	NodeID    string
	URL       string
	Version   string
	NetworkID uint64
	StartedAt time.Time
	SeenAt    time.Time
}

// Database represents a database solution to write block and transaction data
// to. To use another database solution, just implement these methods and
// update the sensor to use the new connection.
type Database interface {
	// WriteBlock records a block delivered whole (NewBlock). The block row is
	// written if ShouldWriteBlocks returns true; the event is written if either
	// ShouldWriteBlockEvents or ShouldWriteFirstBlockEvent returns true, because
	// a whole-block delivery is one event per block per sensor and is the only
	// place a block first seen this way is observed. Transaction facts come
	// from txs, the decoded body: the *types.Block cannot hold Bor state-sync
	// transactions.
	WriteBlock(context.Context, *enode.Node, *types.Block, *bortx.Body, *big.Int, time.Time)

	// WriteBlockHeaders will write the block headers if ShouldWriteBlocks
	// returns true.
	WriteBlockHeaders(context.Context, []*types.Header, time.Time, bool)

	// WriteBlockEvents appends an inbound block event (peer, hash, height, time)
	// for each announcement — one per peer we received the announcement from. The
	// caller decides which announcements to pass (every one for the full per-peer
	// stream, or just the first-seen ones); the backend only appends.
	WriteBlockEvents(context.Context, *enode.Node, []BlockAnnouncement, time.Time)

	// WriteBlockHashFirstSeen records the earliest event for a block hash.
	// Backends that derive first-seen from the event stream (e.g. ClickHouse)
	// treat it as a no-op.
	WriteBlockHashFirstSeen(context.Context, *enode.Node, common.Hash, time.Time)

	// WriteBlockBodyArrival records that a requested block body arrived, at the
	// time it arrived. The announcement carries the height, which the eth block
	// body does not, so backends that key observations by block number can
	// record it. It is called as soon as the body decodes, separately from
	// WriteBlockBody, which waits until the body has been checked.
	WriteBlockBodyArrival(context.Context, BlockAnnouncement, time.Time)

	// WriteBlockBody writes the facts of a block body: its transaction count and
	// ordered transactions (the block row itself comes from WriteBlock or
	// WriteBlockHeaders). It is only called with a body checked against its
	// header -- transactions, uncles and withdrawals -- so tfs, when the body
	// arrived, may be well before the call. ClickHouse writes the body facts if ShouldWriteBlocks and the
	// transactions if ShouldWriteTransactions.
	WriteBlockBody(context.Context, *eth.BlockBody, *bortx.Body, BlockAnnouncement, time.Time)

	// WriteTransactions writes the transaction bodies if ShouldWriteTransactions
	// returns true. Transaction events are recorded separately via
	// WriteTransactionEvents at announcement time.
	WriteTransactions(context.Context, *enode.Node, []*types.Transaction, time.Time)

	// WriteTransactionEvents appends an inbound transaction event (peer, hash,
	// time) for each hash — the tx mirror of WriteBlockEvents. The caller
	// decides which hashes to pass (every announcement for the full per-peer
	// stream, or just the first-seen ones); the backend only appends.
	WriteTransactionEvents(context.Context, *enode.Node, []common.Hash, time.Time)

	// WritePeers will write the connected peers to the database.
	WritePeers(context.Context, []*p2p.Peer, time.Time)

	// WritePeerMessages writes one traffic window for a peer if
	// ShouldWritePeerMessages returns true. Each key with counts is one row.
	WritePeerMessages(context.Context, *enode.Node, PeerMessageWindow)

	// WritePeerSession writes an ended peer session if ShouldWritePeerSessions
	// returns true.
	WritePeerSession(context.Context, PeerSession)

	// WriteSensor records the sensor's own identity if ShouldWriteSensor returns
	// true. The sensor calls it at startup, on every peer snapshot and on
	// shutdown, so SeenAt shows when it was last running. The shutdown call
	// comes after the p2p server has stopped, with the URL from the last
	// snapshot and a context that is never cancelled.
	WriteSensor(context.Context, SensorInfo)

	// HasBlock will return whether the block is in the database. If the database
	// client has not been initialized this will always return true.
	HasBlock(context.Context, common.Hash) bool

	MaxConcurrentWrites() int
	ShouldWriteBlocks() bool
	ShouldWriteBlockEvents() bool
	ShouldWriteFirstBlockEvent() bool
	ShouldWriteTransactions() bool
	ShouldWriteTransactionEvents() bool
	ShouldWriteFirstTransactionEvent() bool
	ShouldWritePeers() bool
	ShouldWritePeerMessages() bool
	ShouldWritePeerSessions() bool
	ShouldWriteSensor() bool

	// NodeList will return a list of enode URLs.
	NodeList(ctx context.Context, limit int) ([]string, error)

	// Close flushes any buffered writes and releases the underlying database
	// connection. It blocks until in-flight writes have drained (or their
	// shutdown flush times out). Implementations with no resources to release
	// return nil.
	Close() error
}
