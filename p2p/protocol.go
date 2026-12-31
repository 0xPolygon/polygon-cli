package p2p

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/forkid"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	ethp2p "github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/0xPolygon/polygon-cli/p2p/bortx"
	"github.com/0xPolygon/polygon-cli/p2p/database"
	ds "github.com/0xPolygon/polygon-cli/p2p/datastructures"
)

const (
	// maxQueuedBlockAnns is the maximum number of block announcements to queue
	// before dropping. Matches Bor.
	maxQueuedBlockAnns = 4
)

// protocolLengths maps protocol versions to their message counts.
var protocolLengths = map[uint]uint64{
	66: 17,
	67: 17,
	68: 17,
	69: 18,
}

// conn represents an individual connection with a peer.
type conn struct {
	sensorID string
	node     *enode.Node
	logger   zerolog.Logger
	rw       ethp2p.MsgReadWriter
	db       database.Database
	peer     *ethp2p.Peer

	// requests is used to store the request ID and the announced block (hash and
	// height). This is used when fetching block bodies because the eth protocol
	// block bodies carry neither the hash nor the height of the block they belong
	// to, and observations are keyed by height.
	requests   *ds.LRU[uint64, database.BlockAnnouncement]
	requestNum uint64

	// parents tracks hashes of blocks requested as parents to mark them
	// with IsParent=true when writing to the database.
	parents *ds.LRU[common.Hash, struct{}]

	// conns provides access to the global connection manager, which includes
	// the blocks cache shared across all peers.
	conns *Conns

	// connectedAt stores when this peer connection was established.
	connectedAt time.Time

	// peerURL is cached to avoid repeated URLv4() calls.
	peerURL string

	// Broadcast flags control what gets rebroadcasted to other peers
	shouldBroadcastTx          bool
	shouldBroadcastTxHashes    bool
	shouldBroadcastBlocks      bool
	shouldBroadcastBlockHashes bool

	// Known caches track what this peer has seen to avoid redundant sends.
	// knownTxs uses a bloom filter for memory efficiency (~40KB vs ~4MB per peer).
	// knownBlocks uses a simple bounded set for lower memory overhead than the generic LRU.
	knownTxs    *ds.BloomSet
	knownBlocks *ds.BoundedSet[common.Hash]

	// messages counts this peer's messages for the API and, when traffic is
	// written, for the database's traffic windows.
	messages *PeerMessages

	// statusDone is set once the status exchange succeeds. Only the protocol
	// goroutine reads or writes it.
	statusDone bool

	// Broadcast queues for per-peer rate limiting. These decouple message
	// reception from broadcasting to prevent flooding peers with immediate
	// broadcasts.
	txAnnounce    chan []common.Hash
	blockAnnounce chan NewBlockHashesPacket
	closeCh       chan struct{}

	// version stores the negotiated eth protocol version (e.g., 68 or 69).
	version uint

	// latestBlock tracks the most recent block information received from this
	// peer via NewBlock, NewBlockHashes, or BlockRangeUpdate messages.
	// Hash and number are combined in a single struct to ensure consistency.
	latestBlock *ds.Locked[latestBlock]
}

// latestBlock holds the hash and number of the latest block from a peer.
type latestBlock struct {
	Hash   common.Hash
	Number uint64
}

// EthProtocolOptions is the options used when creating a new eth protocol.
type EthProtocolOptions struct {
	Context     context.Context
	Database    database.Database
	GenesisHash common.Hash
	RPC         string
	SensorID    string
	NetworkID   uint64
	Conns       *Conns
	// ForkID is advertised in the status handshake. Peers are not required to
	// share it: each peer checks it against its own chain config, which rejects
	// the sensor if their chains are incompatible. The sensor only rejects a
	// peer on its own fork ID that is past ForkID.Next (see passedNextFork).
	ForkID forkid.ID

	// Cache configurations
	RequestsCache ds.LRUOptions
	ParentsCache  ds.LRUOptions

	// Broadcast flags control what gets rebroadcasted to other peers
	ShouldBroadcastTx          bool
	ShouldBroadcastTxHashes    bool
	ShouldBroadcastBlocks      bool
	ShouldBroadcastBlockHashes bool
}

// NewEthProtocol creates the new eth protocol. This will handle writing the
// status exchange, message handling, and writing blocks/txs to the database.
func NewEthProtocol(version uint, opts EthProtocolOptions) ethp2p.Protocol {
	return ethp2p.Protocol{
		Name:    "eth",
		Version: version,
		Length:  protocolLengths[version],
		Run: func(p *ethp2p.Peer, rw ethp2p.MsgReadWriter) error {
			opts.Conns.running.Add(1)
			defer opts.Conns.peerFinished()

			peerURL := p.Node().URLv4()
			connectedAt := time.Now()
			// Count wire traffic and keep windows only when they will be written.
			messages := NewPeerMessages()
			if opts.Database.ShouldWritePeerMessages() {
				messages = newRecordingPeerMessages(connectedAt)
			}
			rw = &connRW{MsgReadWriter: rw, messages: messages}
			c := &conn{
				sensorID:                   opts.SensorID,
				node:                       p.Node(),
				logger:                     log.With().Str("peer", peerURL).Logger(),
				rw:                         rw,
				db:                         opts.Database,
				requests:                   ds.NewLRU[uint64, database.BlockAnnouncement](opts.RequestsCache),
				requestNum:                 0,
				parents:                    ds.NewLRU[common.Hash, struct{}](opts.ParentsCache),
				peer:                       p,
				conns:                      opts.Conns,
				connectedAt:                connectedAt,
				peerURL:                    peerURL,
				shouldBroadcastTx:          opts.ShouldBroadcastTx,
				shouldBroadcastTxHashes:    opts.ShouldBroadcastTxHashes,
				shouldBroadcastBlocks:      opts.ShouldBroadcastBlocks,
				shouldBroadcastBlockHashes: opts.ShouldBroadcastBlockHashes,
				knownTxs:                   ds.NewBloomSet(opts.Conns.knownTxsBloom),
				knownBlocks:                ds.NewBoundedSet[common.Hash](opts.Conns.knownBlocksMax),
				messages:                   messages,
				txAnnounce:                 make(chan []common.Hash),
				blockAnnounce:              make(chan NewBlockHashesPacket, maxQueuedBlockAnns),
				closeCh:                    make(chan struct{}),
				version:                    version,
				latestBlock:                &ds.Locked[latestBlock]{},
			}

			// Ensure cleanup happens on any exit path (including statusExchange
			// failure), and record the connection's last traffic window and its
			// session once it has ended.
			var err error
			defer func() {
				close(c.closeCh)
				c.finish(opts.Context, err)
				opts.Conns.Remove(c)
			}()

			err = c.serve(version, opts)
			return err
		},
	}
}

// serve runs the status exchange and then handles the peer's messages until
// the connection fails or a handler returns an error.
func (c *conn) serve(version uint, opts EthProtocolOptions) error {
	// Start broadcast loops for per-peer queued broadcasting
	if opts.ShouldBroadcastTxHashes {
		go c.txAnnouncementLoop()
	}
	if opts.ShouldBroadcastBlockHashes {
		go c.blockAnnouncementLoop()
	}

	if err := c.statusExchange(version, opts); err != nil {
		return err
	}

	c.statusDone = true

	// Update logger with peer name now that status exchange is complete
	c.logger = log.With().Str("peer", c.peerURL).Str("peer_name", c.peer.Fullname()).Logger()

	// Send the connection object to the conns manager for RPC broadcasting
	opts.Conns.Add(c)

	ctx := opts.Context

	// Handle all the of the messages here.
	for {
		msg, err := c.rw.ReadMsg()
		if err != nil {
			return err
		}

		switch msg.Code {
		case eth.NewBlockHashesMsg:
			err = c.handleNewBlockHashes(ctx, msg)
		case eth.TransactionsMsg:
			err = c.handleTransactions(ctx, msg)
		case eth.GetBlockHeadersMsg:
			err = c.handleGetBlockHeaders(msg)
		case eth.BlockHeadersMsg:
			err = c.handleBlockHeaders(ctx, msg)
		case eth.GetBlockBodiesMsg:
			err = c.handleGetBlockBodies(msg)
		case eth.BlockBodiesMsg:
			err = c.handleBlockBodies(ctx, msg)
		case eth.NewBlockMsg:
			err = c.handleNewBlock(ctx, msg)
		case eth.NewPooledTransactionHashesMsg:
			err = c.handleNewPooledTransactionHashes(ctx, version, msg)
		case eth.GetPooledTransactionsMsg:
			err = c.handleGetPooledTransactions(msg)
		case eth.PooledTransactionsMsg:
			err = c.handlePooledTransactions(ctx, msg)
		case eth.GetReceiptsMsg:
			err = c.handleGetReceipts(msg)
		case eth.BlockRangeUpdateMsg:
			err = c.handleBlockRangeUpdate(msg)
		default:
			c.logger.Trace().Interface("msg", msg).Send()
		}

		// All the handler functions are built in a way where returning an error
		// should drop the connection. If the connection shouldn't be dropped,
		// then return nil and log the error instead.
		if err != nil {
			c.logger.Error().Err(err).Send()
			return err
		}

		if err = msg.Discard(); err != nil {
			return err
		}
	}
}

// statusExchange performs the eth protocol handshake, using the appropriate
// status packet format based on the negotiated protocol version.
func (c *conn) statusExchange(version uint, opts EthProtocolOptions) error {
	head := c.conns.HeadBlock()

	if version >= eth.ETH69 {
		status := BorStatusPacket69{
			ProtocolVersion: uint32(version),
			NetworkID:       opts.NetworkID,
			TD:              head.TD,
			Genesis:         opts.GenesisHash,
			ForkID:          opts.ForkID,
			EarliestBlock:   head.Block.NumberU64(),
			LatestBlock:     head.Block.NumberU64(),
			LatestBlockHash: head.Block.Hash(),
		}

		return c.statusExchange69(&status)
	}

	status := StatusPacket68{
		ProtocolVersion: uint32(version),
		NetworkID:       opts.NetworkID,
		Genesis:         opts.GenesisHash,
		ForkID:          opts.ForkID,
		Head:            head.Block.Hash(),
		TD:              head.TD,
	}

	return c.statusExchange68(&status)
}

// statusExchange68 will exchange status message for ETH68 and below.
func (c *conn) statusExchange68(packet *StatusPacket68) error {
	errc := make(chan error, 2)

	go func() {
		c.countMsgSent((&StatusPacket68{}).Name(), 1)
		errc <- ethp2p.Send(c.rw, eth.StatusMsg, packet)
	}()

	go func() {
		errc <- c.readStatus68(packet)
	}()

	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()

	for range 2 {
		select {
		case err := <-errc:
			if err != nil {
				return err
			}
		case <-timeout.C:
			return ethp2p.DiscReadTimeout
		}
	}

	return nil
}

// statusExchange69 will exchange status message for ETH69.
func (c *conn) statusExchange69(packet *BorStatusPacket69) error {
	errc := make(chan error, 2)

	go func() {
		c.countMsgSent(packet.Name(), 1)
		errc <- ethp2p.Send(c.rw, eth.StatusMsg, packet)
	}()

	go func() {
		errc <- c.readStatus69(packet)
	}()

	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()

	for range 2 {
		select {
		case err := <-errc:
			if err != nil {
				return err
			}
		case <-timeout.C:
			return ethp2p.DiscReadTimeout
		}
	}

	return nil
}

// checkForkID rejects a peer whose chain diverged at the sensor's next fork,
// and warns when a peer on the sensor's fork ID expects a different next fork.
func (c *conn) checkForkID(local, remote forkid.ID, head *uint64) error {
	if err := passedNextFork(local, remote, head); err != nil {
		c.logger.Debug().Err(err).Msg("Rejecting peer on a chain that diverged at the next fork")
		return err
	}
	if nextForkDiffers(local, remote) {
		c.logger.Warn().
			Str("fork_id", hex.EncodeToString(remote.Hash[:])).
			Uint64("peer_fork_next", remote.Next).
			Uint64("fork_next", local.Next).
			Msg("Peer expects a different next fork; check --fork-next")
	}
	return nil
}

// countMsgReceived increments the Prometheus counter and per-peer message tracking for received messages.
func (c *conn) countMsgReceived(messageName string, count float64) {
	c.conns.metrics.messages.WithLabelValues(messageName, string(MsgReceived)).Add(count)
	c.conns.metrics.messages.WithLabelValues(messageName+PacketSuffix, string(MsgReceived)).Add(1)
	c.messages.IncrementReceived(messageName, int64(count))
}

// countMsgSent increments the Prometheus counter and per-peer message tracking for sent messages.
func (c *conn) countMsgSent(messageName string, count float64) {
	c.conns.metrics.messages.WithLabelValues(messageName, string(MsgSent)).Add(count)
	c.conns.metrics.messages.WithLabelValues(messageName+PacketSuffix, string(MsgSent)).Add(1)
	c.messages.IncrementSent(messageName, int64(count))
}

func (c *conn) readStatus68(packet *StatusPacket68) error {
	msg, err := c.rw.ReadMsg()
	if err != nil {
		return err
	}

	if msg.Code != eth.StatusMsg {
		return errors.New("expected status message code")
	}

	var status StatusPacket68
	if err := msg.Decode(&status); err != nil {
		return err
	}
	c.countMsgReceived(status.Name(), 1)

	if status.NetworkID != packet.NetworkID {
		return fmt.Errorf("network ID mismatch: %d (!= %d)", status.NetworkID, packet.NetworkID)
	}
	if status.Genesis != packet.Genesis {
		return fmt.Errorf("genesis mismatch: %v (!= %v)", status.Genesis, packet.Genesis)
	}
	if err := c.checkForkID(packet.ForkID, status.ForkID, nil); err != nil {
		return err
	}

	c.logger.Info().
		Interface("status", status).
		Str("fork_id", hex.EncodeToString(status.ForkID.Hash[:])).
		Uint64("fork_next", status.ForkID.Next).
		Msg("New peer")

	return nil
}

func (c *conn) readStatus69(packet *BorStatusPacket69) error {
	msg, err := c.rw.ReadMsg()
	if err != nil {
		return err
	}

	if msg.Code != eth.StatusMsg {
		return errors.New("expected status message code")
	}

	var status BorStatusPacket69
	if err := msg.Decode(&status); err != nil {
		return err
	}
	c.countMsgReceived(status.Name(), 1)

	if status.NetworkID != packet.NetworkID {
		return fmt.Errorf("network ID mismatch: %d (!= %d)", status.NetworkID, packet.NetworkID)
	}
	if status.Genesis != packet.Genesis {
		return fmt.Errorf("genesis mismatch: %v (!= %v)", status.Genesis, packet.Genesis)
	}
	if err := c.checkForkID(packet.ForkID, status.ForkID, &status.LatestBlock); err != nil {
		return err
	}

	c.logger.Info().
		Interface("status", status).
		Str("fork_id", hex.EncodeToString(status.ForkID.Hash[:])).
		Uint64("fork_next", status.ForkID.Next).
		Uint64("earliest_block", status.EarliestBlock).
		Uint64("latest_block", status.LatestBlock).
		Msg("New peer")

	return nil
}

// handleBlockRangeUpdate handles BlockRangeUpdateMsg (ETH69).
// This message announces the peer's available block range.
func (c *conn) handleBlockRangeUpdate(msg ethp2p.Msg) error {
	var packet eth.BlockRangeUpdatePacket
	if err := msg.Decode(&packet); err != nil {
		c.logger.Warn().Err(err).Msg("Failed to decode BlockRangeUpdate")
		return nil
	}

	c.countMsgReceived(packet.Name(), 1)
	c.logger.Debug().
		Uint64("earliest", packet.EarliestBlock).
		Uint64("latest", packet.LatestBlock).
		Hex("hash", packet.LatestBlockHash[:]).
		Msg("Received BlockRangeUpdate")

	// Update latest block info atomically if this block is newer
	c.latestBlock.Update(func(curr latestBlock) (latestBlock, bool) {
		if packet.LatestBlock > curr.Number {
			return latestBlock{Hash: packet.LatestBlockHash, Number: packet.LatestBlock}, true
		}
		return curr, false
	})

	return nil
}

// getBlockData will send GetBlockHeaders and/or GetBlockBodies requests to the
// peer based on what parts of the block we already have. It will return an error
// if sending either of the requests failed. The isParent parameter indicates if
// this block is being fetched as a parent block.
func (c *conn) getBlockData(ann database.BlockAnnouncement, cache BlockCache, isParent bool) error {
	hash := ann.Hash
	// Only request header if we don't have it
	if cache.Header == nil {
		headersRequest := &GetBlockHeaders{
			GetBlockHeadersRequest: &eth.GetBlockHeadersRequest{
				// Providing both the hash and number will result in a `both origin
				// hash and number` error.
				Origin: eth.HashOrNumber{Hash: hash},
				Amount: 1,
			},
		}

		if isParent {
			c.parents.Add(hash, struct{}{})
		}

		c.countMsgSent(headersRequest.Name(), 1)
		if err := ethp2p.Send(c.rw, eth.GetBlockHeadersMsg, headersRequest); err != nil {
			return err
		}
	}

	// Only request body if we don't have it
	if cache.Body == nil {
		c.requestNum++
		c.requests.Add(c.requestNum, ann)

		bodiesRequest := &GetBlockBodies{
			RequestId:             c.requestNum,
			GetBlockBodiesRequest: []common.Hash{hash},
		}

		c.countMsgSent(bodiesRequest.Name(), 1)
		if err := ethp2p.Send(c.rw, eth.GetBlockBodiesMsg, bodiesRequest); err != nil {
			return err
		}
	}

	return nil
}

// getParentBlock will send a request to the peer if the parent of the header
// does not exist in the database. It only fetches parents back to the oldest
// block (initialized to the head block at sensor startup).
func (c *conn) getParentBlock(ctx context.Context, header *types.Header) error {
	if !c.db.ShouldWriteBlocks() {
		return nil
	}

	oldestBlock := c.conns.OldestBlock()
	if oldestBlock == nil {
		return nil
	}

	// Check cache first before querying the database
	cache, ok := c.conns.Blocks().Peek(header.ParentHash)
	if ok && cache.Header != nil && cache.Body != nil {
		return nil
	}

	// Don't fetch parents older than our starting point (oldest block)
	if c.db.HasBlock(ctx, header.ParentHash) || header.Number.Cmp(oldestBlock.Number) != 1 {
		return nil
	}

	c.logger.Info().
		Str("hash", header.ParentHash.Hex()).
		Str("number", new(big.Int).Sub(header.Number, big.NewInt(1)).String()).
		Msg("Fetching missing parent block")

	// The parent sits one below this header, so the height is known without
	// fetching it.
	parent := database.BlockAnnouncement{
		Hash:   header.ParentHash,
		Number: header.Number.Uint64() - 1,
	}
	return c.getBlockData(parent, cache, true)
}

// eventHashes selects which announced hashes to record as inbound events: every
// announcement for the full per-peer stream, only the first-seen hashes for
// first-seen mode, or none if neither is enabled.
func eventHashes(all, firstSeen []common.Hash, full, firstOnly bool) []common.Hash {
	switch {
	case full:
		return all
	case firstOnly:
		return firstSeen
	default:
		return nil
	}
}

// eventAnnouncements is eventHashes for announcements that carry their height.
func eventAnnouncements(all, firstSeen []database.BlockAnnouncement, full, firstOnly bool) []database.BlockAnnouncement {
	switch {
	case full:
		return all
	case firstOnly:
		return firstSeen
	default:
		return nil
	}
}

func (c *conn) handleNewBlockHashes(ctx context.Context, msg ethp2p.Msg) error {
	var packet NewBlockHashesPacket
	if err := msg.Decode(&packet); err != nil {
		return err
	}

	tfs := time.Now()

	c.countMsgReceived(packet.Name(), float64(len(packet)))

	// The decoded packet is the full per-peer event stream, passed as-is.
	// uniqueAnns collects the first-seen subset for first-seen events and
	// rebroadcast.
	uniqueAnns := make([]database.BlockAnnouncement, 0, len(packet))

	for _, entry := range packet {
		hash := entry.Hash

		// Update latest block info atomically if this block is newer
		c.latestBlock.Update(func(current latestBlock) (latestBlock, bool) {
			if entry.Number > current.Number {
				return latestBlock{Hash: hash, Number: entry.Number}, true
			}
			return current, false
		})

		// Mark as known from this peer
		c.addKnownBlock(hash)

		// Skip only if we already hold the complete block. A hash-only or
		// partial cache entry must still (re-)fetch: other peers announcing the
		// same hash give additional fetch attempts, so a single peer that never
		// serves the header/body no longer strands the block as a hash-only
		// marker.
		cache, ok := c.conns.Blocks().Peek(hash)
		if ok && cache.Header != nil && cache.Body != nil {
			continue
		}

		// Reserve the cache slot atomically. existed marks first-seen so the
		// hash-first-seen event and block-event write happen exactly once, even
		// across re-announcements from multiple peers.
		existed := c.conns.Blocks().Update(hash, func(v BlockCache) BlockCache {
			return v
		})
		if !existed {
			// Write hash first seen time immediately for new blocks.
			c.db.WriteBlockHashFirstSeen(ctx, c.node, hash, tfs)
			uniqueAnns = append(uniqueAnns, entry)
		}

		// Request only the parts we don't have yet (getBlockData inspects the
		// cache entry and asks for the missing header and/or body).
		if err := c.getBlockData(entry, cache, false); err != nil {
			return err
		}
	}

	// Record inbound block events: the full per-peer stream (every peer that
	// announced) or only the first-seen hashes, per the flags.
	c.db.WriteBlockEvents(ctx, c.node,
		eventAnnouncements(packet, uniqueAnns, c.db.ShouldWriteBlockEvents(), c.db.ShouldWriteFirstBlockEvent()), tfs)

	// Only newly-seen hashes are rebroadcast.
	if len(uniqueAnns) == 0 {
		return nil
	}

	// When signer validation is enabled, defer the hash rebroadcast to
	// handleBlockHeaders so the fetched header can be validated first. Body
	// requests (getBlockData above) are intentionally not gated. When
	// validation is disabled, rebroadcast the announced hashes immediately.
	if !c.conns.ValidatesSigners() {
		uniqueHashes := make([]common.Hash, 0, len(uniqueAnns))
		uniqueNumbers := make([]uint64, 0, len(uniqueAnns))
		for _, ann := range uniqueAnns {
			uniqueHashes = append(uniqueHashes, ann.Hash)
			uniqueNumbers = append(uniqueNumbers, ann.Number)
		}
		go c.conns.BroadcastBlockHashes(uniqueHashes, uniqueNumbers)
	}

	return nil
}

// addKnownTx adds a transaction hash to the known tx cache.
func (c *conn) addKnownTx(hash common.Hash) {
	if !c.shouldBroadcastTx && !c.shouldBroadcastTxHashes {
		return
	}

	c.knownTxs.Add(hash)
}

// addKnownBlock adds a block hash to the known block cache.
func (c *conn) addKnownBlock(hash common.Hash) {
	if !c.shouldBroadcastBlocks && !c.shouldBroadcastBlockHashes {
		return
	}

	c.knownBlocks.Add(hash)
}

// filterUnknownTxHashes returns hashes that the peer does not know about.
// Uses batch bloom filter lookup to acquire the lock once.
func (c *conn) filterUnknownTxHashes(hashes []common.Hash) []common.Hash {
	if !c.shouldBroadcastTx && !c.shouldBroadcastTxHashes {
		return nil
	}

	return c.knownTxs.FilterNotContained(hashes)
}

// addKnownTxHashes marks multiple transaction hashes as known for this peer.
// Uses batch bloom filter insert to acquire the lock once.
func (c *conn) addKnownTxHashes(hashes []common.Hash) {
	if !c.shouldBroadcastTx && !c.shouldBroadcastTxHashes {
		return
	}

	c.knownTxs.AddMany(hashes)
}

// hasKnownBlock checks if a block hash is in the known block cache.
func (c *conn) hasKnownBlock(hash common.Hash) bool {
	if !c.shouldBroadcastBlocks && !c.shouldBroadcastBlockHashes {
		return false
	}

	return c.knownBlocks.Contains(hash)
}

// txAnnouncementLoop schedules transaction hash announcements to the peer.
// Matches Bor's announceTransactions pattern: async sends with internal queue.
func (c *conn) txAnnouncementLoop() {
	var (
		queue  []common.Hash         // Queue of hashes to announce
		done   chan struct{}         // Non-nil if background announcer is running
		fail   = make(chan error, 1) // Channel used to receive network error
		failed bool                  // Flag whether a send failed
	)

	for {
		// If there's no in-flight announce running, check if a new one is needed
		if done == nil && len(queue) > 0 {
			var pending []common.Hash
			pending, queue = c.prepareTxAnnouncements(queue)

			// If there's anything available to transfer, fire up an async writer
			if len(pending) > 0 {
				done = make(chan struct{})
				go func() {
					if err := c.sendTxAnnouncements(pending); err != nil {
						fail <- err
						return
					}
					close(done)
				}()
			}
		}

		// Transfer goroutine may or may not have been started, listen for events
		select {
		case hashes := <-c.txAnnounce:
			if !failed {
				queue = c.enqueueTxHashes(queue, hashes)
			}

		case <-done:
			done = nil

		case <-fail: //nolint:errcheck
			failed = true

		case <-c.closeCh:
			return
		}
	}
}

// prepareTxAnnouncements extracts a batch of unknown tx hashes from the queue
// up to maxTxPacketSize bytes. Returns the pending hashes and remaining queue.
func (c *conn) prepareTxAnnouncements(queue []common.Hash) (pending, remaining []common.Hash) {
	// Calculate max hashes we can send based on packet size limit
	maxHashes := min(c.conns.maxTxPacketSize/common.HashLength, len(queue))

	// Filter out known hashes in a single lock operation
	pending = c.knownTxs.FilterNotContained(queue[:maxHashes])
	remaining = queue[:copy(queue, queue[maxHashes:])]
	return pending, remaining
}

// enqueueTxHashes adds hashes to the queue, dropping oldest if over capacity.
func (c *conn) enqueueTxHashes(queue, hashes []common.Hash) []common.Hash {
	queue = append(queue, hashes...)
	maxQueued := c.conns.maxQueuedTxs
	if len(queue) > maxQueued {
		queue = queue[:copy(queue, queue[len(queue)-maxQueued:])]
	}
	return queue
}

// sendTxAnnouncements sends a batch of transaction hashes to the peer.
// It looks up each transaction from the cache to populate Types and Sizes
// as required by the ETH68 protocol.
func (c *conn) sendTxAnnouncements(hashes []common.Hash) error {
	// Batch lookup all transactions in a single lock operation.
	// Skip hashes where the transaction is no longer in cache.
	pending, txs := c.conns.PeekTxsWithHashes(hashes)
	if len(pending) == 0 {
		return nil
	}

	// Build Types and Sizes from the found transactions.
	pendingTypes := make([]byte, len(txs))
	pendingSizes := make([]uint32, len(txs))
	for i, tx := range txs {
		pendingTypes[i] = tx.Type()
		pendingSizes[i] = uint32(tx.Size())
	}

	packet := eth.NewPooledTransactionHashesPacket71{
		Types:  pendingTypes,
		Sizes:  pendingSizes,
		Hashes: pending,
	}
	c.countMsgSent(packet.Name(), float64(len(pending)))
	if err := ethp2p.Send(c.rw, eth.NewPooledTransactionHashesMsg, packet); err != nil {
		c.logger.Debug().Err(err).Msg("Failed to send tx announcements")
		return err
	}

	// Mark all hashes as known in a single lock operation
	c.knownTxs.AddMany(pending)
	return nil
}

// blockAnnouncementLoop drains the blockAnnounce queue and sends block
// announcements. Matches Bor's broadcastBlocks pattern.
func (c *conn) blockAnnouncementLoop() {
	for {
		select {
		case packet := <-c.blockAnnounce:
			if c.sendBlockAnnouncements(packet) != nil {
				return
			}
		case <-c.closeCh:
			return
		}
	}
}

// sendBlockAnnouncements sends a batch of block hashes to the peer,
// filtering out blocks the peer already knows about.
func (c *conn) sendBlockAnnouncements(packet NewBlockHashesPacket) error {
	// Filter to only unknown blocks
	var filtered NewBlockHashesPacket
	for _, entry := range packet {
		if !c.hasKnownBlock(entry.Hash) {
			filtered = append(filtered, entry)
		}
	}

	if len(filtered) == 0 {
		return nil
	}

	c.countMsgSent(filtered.Name(), float64(len(filtered)))
	if err := ethp2p.Send(c.rw, eth.NewBlockHashesMsg, filtered); err != nil {
		c.logger.Debug().Err(err).Msg("Failed to send block announcements")
		return err
	}
	for _, entry := range filtered {
		c.addKnownBlock(entry.Hash)
	}
	return nil
}

// decodeTx attempts to decode a transaction from an RLP-encoded raw value.
func (c *conn) decodeTx(raw []byte) *types.Transaction {
	if len(raw) == 0 {
		return nil
	}

	// Try decoding as RLP-wrapped bytes first (legacy format)
	var bytes []byte
	if rlp.DecodeBytes(raw, &bytes) == nil {
		tx := new(types.Transaction)
		err := tx.UnmarshalBinary(bytes)
		if err == nil {
			return tx
		}

		// bytes[0] only after a length check: 0x80 is a valid RLP empty string, so
		// DecodeBytes succeeds with an empty slice and indexing it panicked. That
		// panic runs on the peer's own Protocol.Run goroutine, which geth does not
		// recover around, so a three-byte message from any peer killed the process.
		txType := -1
		if len(bytes) > 0 {
			txType = int(bytes[0])
		}
		c.countTxDecodeError()
		c.logger.Warn().
			Err(err).
			Int("type", txType).
			Int("size", len(bytes)).
			Str("hash", crypto.Keccak256Hash(bytes).Hex()).
			Msg("Failed to decode transaction")

		return nil
	}

	// Try decoding as raw binary (typed transaction format)
	tx := new(types.Transaction)
	err := tx.UnmarshalBinary(raw)
	if err == nil {
		return tx
	}

	// raw is guaranteed non-empty by the guard at the top of this function; the
	// length check is repeated so the two log sites read the same way and neither
	// depends on a guard twenty lines above it.
	prefix := -1
	if len(raw) > 0 {
		prefix = int(raw[0])
	}
	c.countTxDecodeError()
	c.logger.Warn().
		Err(err).
		Int("prefix", prefix).
		Int("size", len(raw)).
		Str("hash", crypto.Keccak256Hash(raw).Hex()).
		Msg("Failed to decode transaction")

	return nil
}

// countTxDecodeError records a transaction that arrived from a peer but could
// not be decoded, from either source that carries one: a transaction message,
// where the transaction is dropped on its own, or a block body, where one
// undecodable transaction makes decodeTxsStrict reject the whole block. Neither
// reaches the cache, the database or the broadcast path, so this counter is the
// only place they are visible -- but a spike in it is not necessarily mempool
// spam, and the peer logs say which source it came from.
func (c *conn) countTxDecodeError() {
	if c.conns == nil {
		return
	}

	c.conns.metrics.txDecodeErrors.Inc()
}

// decodeTxsStrict decodes every transaction or fails.
//
// decodeTxs below is lenient on purpose: a Transactions or PooledTransactions packet
// is a batch of INDEPENDENT transactions, so dropping one that will not decode loses
// exactly that transaction. A block body is not a batch -- the block hash commits to
// txRoot, which commits to every transaction in order -- so silently dropping one
// yields a body that is not the body for that hash. Re-encoded and written, it gave
// block_bodies a tx_count short by the dropped transactions and shifted every later
// block_txs.tx_index down, keyed by a hash whose real contents were different. Both
// tables are ReplacingMergeTree, so the corrupt row could win the merge against an
// honest sensor's and persist.
//
// This does not verify the body against the header's txRoot -- the header arrives on
// a separate round trip and may not be held yet -- so a peer can still substitute a
// well-formed body for a hash it does not belong to. Failing closed on undecodable
// input is the part that can be done here.
//
// Bor state-sync transactions (type 0x7f) are part of the body and of txRoot but
// cannot be decoded into a go-ethereum transaction, so they are validated and
// hashed from their encoding instead (see bortx) rather than rejecting the block.
func (c *conn) decodeTxsStrict(rawTxs []rlp.RawValue) (*bortx.Body, error) {
	body, err := bortx.Decode(rawTxs)
	if err != nil {
		c.countTxDecodeError()
		var decodeErr *bortx.DecodeError
		if errors.As(err, &decodeErr) {
			c.logger.Warn().
				Err(decodeErr.Err).
				Int("type", decodeErr.Type).
				Int("size", decodeErr.Size).
				Str("hash", decodeErr.Hash.Hex()).
				Msg("Failed to decode transaction")
		}
		return nil, err
	}
	return body, nil
}

// newRawBlockBody builds an eth.BlockBody from a decoded body. Its transactions
// come from the body's encoding rather than from go-ethereum transactions, which
// cannot hold Bor state-sync transactions; a body served or stored without them
// is not the body its block hash commits to.
func newRawBlockBody(txs *bortx.Body, uncles []*types.Header, withdrawals []*types.Withdrawal) (*eth.BlockBody, error) {
	txList, err := txs.RawList()
	if err != nil {
		return nil, fmt.Errorf("failed to encode transactions: %w", err)
	}
	uncleList, err := rlp.EncodeToRawList(uncles)
	if err != nil {
		return nil, fmt.Errorf("failed to encode uncles: %w", err)
	}
	var withdrawalList *rlp.RawList[*types.Withdrawal]
	if withdrawals != nil {
		wl, err := rlp.EncodeToRawList(withdrawals)
		if err != nil {
			return nil, fmt.Errorf("failed to encode withdrawals: %w", err)
		}
		withdrawalList = &wl
	}
	return &eth.BlockBody{
		Transactions: txList,
		Uncles:       uncleList,
		Withdrawals:  withdrawalList,
	}, nil
}

// decodeTxs decodes a list of transactions, returning only successfully decoded ones.
func (c *conn) decodeTxs(rawTxs []rlp.RawValue) []*types.Transaction {
	var txs []*types.Transaction

	for _, raw := range rawTxs {
		if tx := c.decodeTx(raw); tx != nil {
			txs = append(txs, tx)
		}
	}

	return txs
}

// processTransactions handles the common logic for processing incoming transactions
// from both TransactionsMsg and PooledTransactionsMsg. It marks transactions as known,
// filters duplicates via cache, writes new transactions to database, and broadcasts.
func (c *conn) processTransactions(ctx context.Context, txs []*types.Transaction, tfs time.Time) {
	// Mark transactions as known from this peer
	for _, tx := range txs {
		c.addKnownTx(tx.Hash())
	}

	// Check cache FIRST to filter out already-seen transactions
	newTxs := make([]*types.Transaction, 0, len(txs))
	for _, tx := range txs {
		if _, exists := c.conns.GetTx(tx.Hash()); !exists {
			newTxs = append(newTxs, tx)
		}
	}

	// Add to cache BEFORE writing (prevents duplicate writes from other peers)
	c.conns.AddTxs(newTxs)

	// Only write NEW transactions (cache miss = needs DB write)
	if len(newTxs) > 0 {
		c.db.WriteTransactions(ctx, c.node, newTxs, tfs)
	}

	// Everything the peer sent is cached and recorded above; only the subset a
	// real node would accept gets forwarded, so a peer feeding us junk cannot
	// use the sensor to amplify it.
	broadcastTxs, broadcastHashes := c.conns.FilterBroadcastableTxs(newTxs)

	// Broadcast transactions or hashes to other peers asynchronously
	go c.conns.BroadcastTxs(types.Transactions(broadcastTxs))
	go c.conns.BroadcastTxHashes(broadcastHashes)
}

func (c *conn) handleTransactions(ctx context.Context, msg ethp2p.Msg) error {
	payload, err := io.ReadAll(msg.Payload)
	if err != nil {
		return fmt.Errorf("failed to read transactions payload: %w", err)
	}

	var rawTxs []rlp.RawValue
	if err := rlp.DecodeBytes(payload, &rawTxs); err != nil {
		c.logger.Warn().Err(err).Msg("Failed to decode transactions")
		return nil
	}

	txs := c.decodeTxs(rawTxs)
	c.countMsgReceived((&eth.TransactionsPacket{}).Name(), float64(len(txs)))
	c.processTransactions(ctx, txs, time.Now())

	return nil
}

func (c *conn) handleGetBlockHeaders(msg ethp2p.Msg) error {
	var request eth.GetBlockHeadersPacket
	if err := msg.Decode(&request); err != nil {
		return err
	}

	c.countMsgReceived(request.Name(), 1)

	// Try to serve from cache if we have the block
	var headers []*types.Header
	if cache, ok := c.conns.Blocks().Peek(request.Origin.Hash); ok && cache.Header != nil {
		headers = []*types.Header{cache.Header}
	}

	headerList, err := rlp.EncodeToRawList(headers)
	if err != nil {
		return fmt.Errorf("failed to encode headers: %w", err)
	}
	response := &eth.BlockHeadersPacket{
		RequestId: request.RequestId,
		List:      headerList,
	}
	c.countMsgSent((*eth.BlockHeadersRequest)(nil).Name(), float64(len(headers)))
	return ethp2p.Send(c.rw, eth.BlockHeadersMsg, response)
}

func (c *conn) handleBlockHeaders(ctx context.Context, msg ethp2p.Msg) error {
	var packet eth.BlockHeadersPacket
	if err := msg.Decode(&packet); err != nil {
		return err
	}

	tfs := time.Now()

	headers, err := packet.List.Items()
	if err != nil {
		return fmt.Errorf("failed to decode block headers: %w", err)
	}
	if len(headers) == 0 {
		return nil
	}

	c.countMsgReceived((*eth.BlockHeadersRequest)(nil).Name(), float64(len(headers)))

	// Write any body that arrived before its header, now that it can be checked.
	// This runs first so a failed parent fetch below cannot leave it held.
	for _, header := range headers {
		c.releasePendingBody(ctx, header)
	}

	for _, header := range headers {
		if err := c.getParentBlock(ctx, header); err != nil {
			return err
		}
	}

	// Check if any of these headers were requested as parent blocks
	_, isParent := c.parents.Remove(headers[0].Hash())

	c.db.WriteBlockHeaders(ctx, headers, tfs, isParent)

	// Cache each header and, for the announced header, perform the deferred
	// signer-validated hash rebroadcast.
	var head *types.Header
	for i, header := range headers {
		c.cacheAndAnnounceHeader(header, isParent, i == 0)

		if head == nil || header.Number.Cmp(head.Number) > 0 {
			head = header
		}
	}

	if head != nil {
		c.conns.UpdateHeadBlock(NewBlockPacket{
			Block: types.NewBlockWithHeader(head),
			TD:    c.conns.HeadBlock().TD,
		})
	}

	return nil
}

// cacheAndAnnounceHeader recovers the signer of a fetched header and, when its
// signer is a known validator (or caching is unrestricted), retains it in the
// serving cache. For the announced header (not a parent fetch) it performs the
// deferred hash rebroadcast when signer validation is enabled — rebroadcasting
// validator-signed blocks and logging the rest. When validation is disabled the
// hash was already rebroadcast in handleNewBlockHashes.
func (c *conn) cacheAndAnnounceHeader(header *types.Header, isParent, announce bool) {
	signer, known, rerr := c.conns.RecoverSigner(header)

	if c.conns.ShouldCachePayload(known) {
		c.conns.Blocks().Update(header.Hash(), func(cache BlockCache) BlockCache {
			// A body cached before this header was not checked against it; drop it
			// if it does not match, so it is never served or completed as the head.
			if want := headerBodyRoot(header); cache.Body != nil && cache.BodyRoot != want {
				c.logBodyRootMismatch(header.Hash(), want, cache.BodyRoot)
				cache.Body = nil
				cache.BodyRoot = common.Hash{}
			}
			cache.Header = header
			return cache
		})
	} else {
		// Unknown-signer block under cache-only-validated: drop the entry so any
		// body cached provisionally (before this header arrived) is evicted and
		// never served. The block is still recorded to the database elsewhere.
		c.conns.Blocks().Remove(header.Hash())
	}

	if !announce || isParent || !c.conns.ValidatesSigners() {
		return
	}

	if known {
		go c.conns.BroadcastBlockHashes(
			[]common.Hash{header.Hash()},
			[]uint64{header.Number.Uint64()},
		)
		return
	}

	c.logger.Debug().
		Str("hash", header.Hash().Hex()).
		Uint64("number", header.Number.Uint64()).
		Str("signer", signer.Hex()).
		Str("peer_id", c.node.ID().String()).
		Uint("eth_version", c.version).
		Time("peer_connected_at", c.connectedAt).
		AnErr("recover_err", rerr).
		Msg("Skipping block hash rebroadcast, signer not in validator set")
}

func (c *conn) handleGetBlockBodies(msg ethp2p.Msg) error {
	var request eth.GetBlockBodiesPacket
	if err := msg.Decode(&request); err != nil {
		return err
	}

	c.countMsgReceived(request.Name(), float64(len(request.GetBlockBodiesRequest)))

	// Try to serve from cache. Require the header to be cached too: we only
	// cache validated headers, so this ensures we never serve a body that is
	// only held provisionally (its signer not yet validated).
	var bodies []*eth.BlockBody
	for _, hash := range request.GetBlockBodiesRequest {
		if cache, ok := c.conns.Blocks().Peek(hash); ok && cache.Header != nil && cache.Body != nil {
			bodies = append(bodies, cache.Body)
		}
	}

	// Convert to non-pointer slice for encoding
	bodiesForRLP := make([]eth.BlockBody, len(bodies))
	for i, b := range bodies {
		bodiesForRLP[i] = *b
	}
	bodyList, err := rlp.EncodeToRawList(bodiesForRLP)
	if err != nil {
		return fmt.Errorf("failed to encode block bodies: %w", err)
	}
	response := &eth.BlockBodiesPacket{
		RequestId: request.RequestId,
		List:      bodyList,
	}
	c.countMsgSent((*eth.BlockBodiesResponse)(nil).Name(), float64(len(bodies)))
	return ethp2p.Send(c.rw, eth.BlockBodiesMsg, response)
}

func (c *conn) handleBlockBodies(ctx context.Context, msg ethp2p.Msg) error {
	var packet eth.BlockBodiesRLPPacket
	if err := msg.Decode(&packet); err != nil {
		return err
	}

	tfs := time.Now()

	if len(packet.BlockBodiesRLPResponse) == 0 {
		return nil
	}

	c.countMsgReceived((*eth.BlockBodiesResponse)(nil).Name(), float64(len(packet.BlockBodiesRLPResponse)))

	ann, ok := c.requests.Get(packet.RequestId)
	if !ok {
		c.logger.Warn().Msg("No block hash found for block body")
		return nil
	}
	hash := ann.Hash
	c.requests.Remove(packet.RequestId)

	// Skip a body the cache already holds checked against its header. A body
	// cached before its header arrived is unchecked and may be wrong, so this one
	// still goes through the gate below.
	cached, inCache := c.conns.Blocks().Peek(hash)
	if inCache && cached.Body != nil && cached.Header != nil {
		return nil
	}

	body, txs, err := c.buildBlockBody(packet.BlockBodiesRLPResponse[0])
	if err != nil {
		c.logger.Warn().Err(err).Msg("Failed to build block body")
		return nil
	}

	c.db.WriteBlockBodyArrival(ctx, ann, tfs)

	// The body is written to the database only once it has been checked against
	// its header, as a NewBlock is. If the header has not arrived yet the
	// body is held, and written (or dropped) when it does: written unchecked, a
	// body for the right hash with a transaction added or removed would land in
	// block_bodies and block_txs under the real block hash, where it can win the
	// merge against honest sensors' rows. The serving cache is checked again
	// below, in the same update that attaches the body, and when the header is
	// cached (cacheAndAnnounceHeader).
	root, err := rawBodyRoot(body, txs)
	if err != nil {
		c.logger.Warn().Err(err).Str("hash", hash.Hex()).Msg("Dropping block body that cannot be checked against its header")
		return nil
	}
	// A matching body held from another peer is written here; this one is then
	// the same body, so it is not written again below.
	released := false
	if inCache && cached.Header != nil {
		if pending, ok := c.takePendingBody(cached.Header); ok {
			c.db.WriteBlockBody(ctx, pending.body, pending.txs, pending.ann, pending.tfs)
			released = true
		}
	}
	// A body is only held for the database, so there is nothing to hold when
	// neither its facts nor its transactions are written.
	writesBody := c.db.ShouldWriteBlocks() || c.db.ShouldWriteTransactions()
	want, known := common.Hash{}, false
	if writesBody {
		want, known = c.conns.bodies.bodyArrived(hash, pendingBody{body: body, txs: txs, ann: ann, tfs: tfs, root: root})
	}
	if known {
		if root != want {
			c.logBodyRootMismatch(hash, want, root)
			return nil
		}
		if !released {
			c.db.WriteBlockBody(ctx, body, txs, ann, tfs)
		}
	}

	// When cache-only-validated is enabled, only retain the body if the block
	// already has a cache entry (the announcement marker, or a cached header).
	// The header and body responses can arrive in any order, so we do NOT gate
	// on the header being present yet: a body that arrives first is held
	// provisionally and completed once the validated header arrives. If the
	// header turns out to be from an unknown signer, cacheAndAnnounceHeader
	// evicts the entry, and a provisional body is never served before its header
	// is cached (see handleGetBlockBodies). When disabled, cache the body
	// unconditionally. The body is written to the database above regardless.
	retainBody := true
	if c.conns.cacheOnlyValidated {
		_, retainBody = c.conns.Blocks().Peek(hash)
	}

	var header *types.Header
	if retainBody {
		c.conns.Blocks().Update(hash, func(cache BlockCache) BlockCache {
			if cache.Header != nil && headerBodyRoot(cache.Header) != root {
				c.logBodyRootMismatch(hash, headerBodyRoot(cache.Header), root)
				return cache
			}
			cache.Body = body
			cache.BodyRoot = root
			header = cache.Header
			return cache
		})
	}

	if header != nil {
		blockUncles, _ := body.Uncles.Items()
		var blockWithdrawals []*types.Withdrawal
		if body.Withdrawals != nil {
			blockWithdrawals, _ = body.Withdrawals.Items()
		}
		c.conns.UpdateHeadBlock(NewBlockPacket{
			Block: assembleBlock(header, txs, blockUncles, blockWithdrawals),
			TD:    c.conns.HeadBlock().TD,
			Txs:   txs,
		})
	}

	return nil
}

// assembleBlock builds the types.Block for a header and decoded body. Bor
// state-sync transactions cannot be held by a types.Block and are left out;
// whatever needs the whole body is given txs or the raw body instead.
func assembleBlock(header *types.Header, txs *bortx.Body, uncles []*types.Header, withdrawals []*types.Withdrawal) *types.Block {
	return types.NewBlockWithHeader(header).WithBody(types.Body{
		Transactions: txs.Txs,
		Uncles:       uncles,
		Withdrawals:  withdrawals,
	})
}

// blockFromRaw builds the types.Block for a decoded NewBlock, after checking its
// transactions, uncles and withdrawals against the header, which the block hash
// commits to.
func blockFromRaw(raw rawBlock, txs *bortx.Body) (*types.Block, error) {
	txRoot := txs.Root()
	if txRoot != raw.Header.TxHash {
		return nil, fmt.Errorf("transaction root %s does not match header %s", txRoot.Hex(), raw.Header.TxHash.Hex())
	}
	if decodedBodyRoot(txRoot, raw.Uncles, raw.Withdrawals) != headerBodyRoot(raw.Header) {
		return nil, errors.New("uncles or withdrawals do not match header")
	}
	return assembleBlock(raw.Header, txs, raw.Uncles, raw.Withdrawals), nil
}

// releasePendingBody records a header's bodyRoot and writes the body that arrived
// before it, if there is one and it matches. A body that does not match is
// dropped unwritten.
func (c *conn) releasePendingBody(ctx context.Context, header *types.Header) {
	if pending, ok := c.takePendingBody(header); ok {
		c.db.WriteBlockBody(ctx, pending.body, pending.txs, pending.ann, pending.tfs)
	}
}

// takePendingBody records a header's bodyRoot and returns the held body that
// matches it, if any, leaving the write to the caller. Held bodies that do not
// match are dropped.
func (c *conn) takePendingBody(header *types.Header) (pendingBody, bool) {
	hash := header.Hash()
	want := headerBodyRoot(header)
	pending, ok, dropped := c.conns.bodies.headerSeen(hash, want)
	for _, root := range dropped {
		c.logBodyRootMismatch(hash, want, root)
	}
	return pending, ok
}

// logBodyRootMismatch logs a block body dropped for not matching its header.
func (c *conn) logBodyRootMismatch(hash, want, got common.Hash) {
	c.logger.Warn().
		Str("hash", hash.Hex()).
		Str("want_body_root", want.Hex()).
		Str("got_body_root", got.Hex()).
		Msg("Dropping block body that does not match its header")
}

// buildBlockBody decodes a raw RLP block body and re-encodes it into an
// eth.BlockBody of raw lists. It also returns the decoded transactions, so
// callers do not decode the body again.
func (c *conn) buildBlockBody(raw []byte) (*eth.BlockBody, *bortx.Body, error) {
	var decoded rawBlockBody
	if err := rlp.DecodeBytes(raw, &decoded); err != nil {
		return nil, nil, fmt.Errorf("failed to decode block body: %w", err)
	}

	txs, err := c.decodeTxsStrict(decoded.Transactions)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to decode block body transactions: %w", err)
	}
	body, err := newRawBlockBody(txs, decoded.Uncles, decoded.Withdrawals)
	if err != nil {
		return nil, nil, err
	}
	return body, txs, nil
}

func (c *conn) handleNewBlock(ctx context.Context, msg ethp2p.Msg) error {
	payload, err := io.ReadAll(msg.Payload)
	if err != nil {
		return fmt.Errorf("failed to read new block payload: %w", err)
	}

	var raw rawNewBlockPacket
	if err = rlp.DecodeBytes(payload, &raw); err != nil {
		c.logger.Warn().Err(err).Msg("Failed to decode new block")
		return nil
	}

	// Strict, and then checked against the header. A NewBlock carries its own
	// header, so unlike the BlockBodies path the body can be verified rather than
	// merely required to parse: DeriveSha over the transactions must equal
	// header.TxHash, which the block hash commits to.
	//
	// Lenient decoding here silently dropped undecodable transactions and kept the
	// peer's header, so block_bodies got a tx_count short by the drops and block_txs
	// had every later tx_index shifted down -- keyed by a real block hash whose real
	// contents differed. Both are ReplacingMergeTree, so that row could beat an
	// honest sensor's and persist.
	//
	// The root is derived from the transactions as received, so Bor state-sync
	// transactions count towards it. The types.Block holds only the transactions
	// go-ethereum can decode; everything that must see the whole body (the
	// serving cache, the database) is given the raw body instead.
	//
	// The header is genuine even when the body is not -- its hash is the block
	// hash -- so a dropped NewBlock still releases any body held for the block.
	txs, err := c.decodeTxsStrict(raw.Block.Txs)
	if err != nil {
		c.logger.Warn().Err(err).Msg("Dropping new block with undecodable transactions")
		c.releasePendingBody(ctx, raw.Block.Header)
		return nil
	}
	block, err := blockFromRaw(raw.Block, txs)
	if err != nil {
		c.logger.Warn().
			Err(err).
			Str("hash", raw.Block.Header.Hash().Hex()).
			Int("txs", len(txs.Hashes)).
			Msg("Dropping new block whose body does not match its header")
		c.releasePendingBody(ctx, raw.Block.Header)
		return nil
	}
	// The raw body is only needed to cache or rebroadcast the block, so it is
	// built at most once, and only if one of those happens.
	body := sync.OnceValues(func() (*eth.BlockBody, error) {
		return newRawBlockBody(txs, raw.Block.Uncles, raw.Block.Withdrawals)
	})
	packet := &NewBlockPacket{Block: block, TD: raw.TD, Txs: txs}

	tfs := time.Now()
	hash := packet.Block.Hash()

	// Take any body for this block that arrived before its header. The NewBlock's
	// own body is written below, so the held one is only written if this handler
	// returns before that.
	pending, hasPending := c.takePendingBody(packet.Block.Header())
	written := false
	defer func() {
		if hasPending && !written {
			c.db.WriteBlockBody(ctx, pending.body, pending.txs, pending.ann, pending.tfs)
		}
	}()

	c.countMsgReceived(packet.Name(), 1)

	// Update latest block info atomically if this block is newer
	blockNum := packet.Block.Number().Uint64()
	c.latestBlock.Update(func(current latestBlock) (latestBlock, bool) {
		if blockNum > current.Number {
			return latestBlock{Hash: hash, Number: blockNum}, true
		}
		return current, false
	})

	// Mark block as known from this peer
	c.addKnownBlock(hash)

	// Set the head block if newer.
	if c.conns.UpdateHeadBlock(*packet) {
		c.logger.Info().
			Str("hash", hash.Hex()).
			Uint64("number", packet.Block.Number().Uint64()).
			Str("td", packet.TD.String()).
			Msg("Updated head block")
	}

	if err = c.getParentBlock(ctx, packet.Block.Header()); err != nil {
		return err
	}

	// Recover the block signer up front. Unknown-signer blocks are recorded to
	// the database below but, when cache-only-validated is enabled, are neither
	// retained in the serving cache nor rebroadcast.
	signer, known, rerr := c.conns.RecoverSigner(packet.Block.Header())

	cached, err := c.cacheFullBlock(ctx, packet, body, hash, known, tfs)
	if err != nil {
		return err
	}
	if cached {
		// Already fully cached by a concurrent peer, whose handler writes the
		// block; nothing more to do.
		written = true
		return nil
	}

	c.db.WriteBlock(ctx, c.node, packet.Block, txs, packet.TD, tfs)
	written = true

	// Only rebroadcast blocks signed by a known validator. Persistence above is
	// unconditional; signer validation gates rebroadcast (and caching) only.
	if !known {
		c.logger.Debug().
			Str("hash", hash.Hex()).
			Uint64("number", packet.Block.NumberU64()).
			Str("signer", signer.Hex()).
			Str("peer_id", c.node.ID().String()).
			Uint("eth_version", c.version).
			Str("td", packet.TD.String()).
			Int("tx_count", len(txs.Hashes)).
			Time("peer_connected_at", c.connectedAt).
			AnErr("recover_err", rerr).
			Msg("Skipping full block rebroadcast, signer not in validator set")
		return nil
	}

	// Broadcast block or block hash to other peers asynchronously. The full block
	// is sent from the raw body, so Bor state-sync transactions go out intact.
	if c.conns.shouldBroadcastBlocks {
		go func() {
			blockBody, encodeErr := body()
			if encodeErr != nil {
				c.logger.Warn().Err(encodeErr).Str("hash", hash.Hex()).Msg("Failed to encode block body for broadcast")
				return
			}
			c.conns.BroadcastBlock(packet.Block, blockBody, packet.TD)
		}()
	}
	go c.conns.BroadcastBlockHashes(
		[]common.Hash{hash},
		[]uint64{packet.Block.Number().Uint64()},
	)

	return nil
}

// cacheFullBlock retains a full block in the serving cache when its signer is a
// known validator (or caching is unrestricted). It returns cached=true if the
// block was already fully cached (by a concurrent peer), so the caller can stop
// early. Unknown-signer blocks are skipped here and recorded to the database by
// the caller instead.
func (c *conn) cacheFullBlock(ctx context.Context, packet *NewBlockPacket, body func() (*eth.BlockBody, error), hash common.Hash, known bool, tfs time.Time) (cached bool, err error) {
	if !c.conns.ShouldCachePayload(known) {
		return false, nil
	}
	blockBody, err := body()
	if err != nil {
		return false, fmt.Errorf("failed to encode block body: %w", err)
	}

	// Atomically check and add to cache to prevent duplicate writes from
	// concurrent peers receiving the same block.
	existed := c.conns.Blocks().Update(hash, func(cache BlockCache) BlockCache {
		if cache.TD != nil {
			cached = true
			return cache
		}
		return BlockCache{
			Header:   packet.Block.Header(),
			Body:     blockBody,
			TD:       packet.TD,
			BodyRoot: headerBodyRoot(packet.Block.Header()),
		}
	})
	if cached {
		return true, nil
	}

	// Write first-seen event for blocks arriving directly (not announced via hash first).
	if !existed {
		c.db.WriteBlockHashFirstSeen(ctx, c.node, hash, tfs)
	}
	return false, nil
}

func (c *conn) handleGetPooledTransactions(msg ethp2p.Msg) error {
	var request eth.GetPooledTransactionsPacket
	if err := msg.Decode(&request); err != nil {
		return err
	}

	c.countMsgReceived(request.Name(), float64(len(request.GetPooledTransactionsRequest)))

	// Try to serve from cache using batch lookup (single read lock operation)
	txs := c.conns.PeekTxs(request.GetPooledTransactionsRequest)

	txList, err := rlp.EncodeToRawList(txs)
	if err != nil {
		return fmt.Errorf("failed to encode pooled transactions: %w", err)
	}
	response := &eth.PooledTransactionsPacket{
		RequestId: request.RequestId,
		List:      txList,
	}
	c.countMsgSent(response.Name(), float64(len(txs)))
	return ethp2p.Send(c.rw, eth.PooledTransactionsMsg, response)
}

// maxPooledTxsPerRequest is the largest GetPooledTransactions request Bor
// serves. Bor (maxPooledTxsServe in eth/protocols/eth/handler.go, since
// 0xPolygon/bor#2418) disconnects a peer that sends a larger one, and
// go-ethereum's own tx fetcher never asks for more than 256 hashes at a time.
const maxPooledTxsPerRequest = 256

func (c *conn) handleNewPooledTransactionHashes(ctx context.Context, version uint, msg ethp2p.Msg) error {
	var hashes []common.Hash
	var name string

	switch version {
	case 66:
		var txs NewPooledTransactionHashes66
		if err := msg.Decode(&txs); err != nil {
			return err
		}
		hashes = txs
		name = "NewPooledTransactionHashes"
	case 67, 68, 69:
		var txs eth.NewPooledTransactionHashesPacket71
		if err := msg.Decode(&txs); err != nil {
			return err
		}
		hashes = txs.Hashes
		name = txs.Name()
	default:
		return errors.New("protocol version not found")
	}

	c.countMsgReceived(name, float64(len(hashes)))

	if !c.db.ShouldWriteTransactions() && !c.db.ShouldWriteTransactionEvents() && !c.db.ShouldWriteFirstTransactionEvent() {
		return nil
	}

	// Record inbound tx events: the full per-peer stream (every announcement)
	// or only the first-seen hashes, per the flags. Done independently of the
	// fetch dedup below so re-announcements from other peers are still recorded.
	if c.db.ShouldWriteTransactionEvents() || c.db.ShouldWriteFirstTransactionEvent() {
		firstSeen := make([]common.Hash, 0, len(hashes))
		for _, hash := range hashes {
			if c.conns.MarkTxSeen(hash) {
				firstSeen = append(firstSeen, hash)
			}
		}
		c.db.WriteTransactionEvents(ctx, c.node,
			eventHashes(hashes, firstSeen, c.db.ShouldWriteTransactionEvents(), c.db.ShouldWriteFirstTransactionEvent()), time.Now())
	}

	// Transaction bodies are only fetched when we're persisting them.
	if !c.db.ShouldWriteTransactions() {
		return nil
	}

	// Filter out transactions we already have in cache to avoid redundant fetches.
	unknown := c.conns.FilterUnknownTxHashes(hashes)
	if len(unknown) == 0 {
		return nil
	}

	// Bor disconnects a peer whose GetPooledTransactions request holds more
	// than maxPooledTxsPerRequest hashes, and its peers announce up to 16384
	// hashes at once, so split the request.
	for len(unknown) > 0 {
		n := min(len(unknown), maxPooledTxsPerRequest)
		request := &eth.GetPooledTransactionsPacket{GetPooledTransactionsRequest: unknown[:n]}
		c.countMsgSent(request.Name(), float64(n))
		if err := ethp2p.Send(c.rw, eth.GetPooledTransactionsMsg, request); err != nil {
			return err
		}
		unknown = unknown[n:]
	}
	return nil
}

func (c *conn) handlePooledTransactions(ctx context.Context, msg ethp2p.Msg) error {
	payload, err := io.ReadAll(msg.Payload)
	if err != nil {
		return fmt.Errorf("failed to read pooled transactions payload: %w", err)
	}

	var raw rawPooledTransactionsPacket
	if err := rlp.DecodeBytes(payload, &raw); err != nil {
		c.logger.Warn().Err(err).Msg("Failed to decode pooled transactions")
		return nil
	}

	txs := c.decodeTxs(raw.Txs)
	c.countMsgReceived((*eth.PooledTransactionsPacket)(nil).Name(), float64(len(txs)))
	c.processTransactions(ctx, txs, time.Now())

	return nil
}

func (c *conn) handleGetReceipts(msg ethp2p.Msg) error {
	var request eth.GetReceiptsPacket69
	if err := msg.Decode(&request); err != nil {
		return err
	}

	c.countMsgReceived(request.Name(), float64(len(request.GetReceiptsRequest)))

	response := &ReceiptsRLPPacket{RequestId: request.RequestId}
	c.countMsgSent((&eth.ReceiptsRLPResponse{}).Name(), 0)
	return ethp2p.Send(c.rw, eth.ReceiptsMsg, response)
}
