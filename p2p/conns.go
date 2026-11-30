package p2p

import (
	"bytes"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	ethp2p "github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/rs/zerolog/log"

	ds "github.com/0xPolygon/polygon-cli/p2p/datastructures"
	"github.com/0xPolygon/polygon-cli/util"
)

// BlockCache stores the actual block data to avoid duplicate fetches and database queries.
type BlockCache struct {
	Header *types.Header
	Body   *eth.BlockBody
	TD     *big.Int
	// BodyRoot is the bodyRoot of Body, set with it, so a body cached before
	// its header can be checked against the header when it arrives without
	// decoding the body again.
	BodyRoot common.Hash
}

// ConnsOptions contains configuration options for creating a new Conns manager.
type ConnsOptions struct {
	BlocksCache                ds.LRUOptions
	TxsCache                   ds.LRUOptions
	KnownTxsBloom              ds.BloomSetOptions
	KnownBlocksMax             int
	Head                       NewBlockPacket
	ShouldBroadcastTx          bool
	ShouldBroadcastTxHashes    bool
	ShouldBroadcastBlocks      bool
	ShouldBroadcastBlockHashes bool
	BroadcastWorkers           int
	TxBatchTimeout             time.Duration
	TxBroadcastQueueSize       int
	MaxTxPacketSize            int
	MaxQueuedTxs               int

	// ValidatorSet, when non-nil, restricts block rebroadcasting to blocks
	// whose recovered signer is a known validator.
	ValidatorSet *ValidatorSet

	// CacheOnlyValidatedBlocks, when true, keeps only validator-signed blocks
	// in the serving cache. Unknown-signer blocks are still persisted to the
	// database but their header/body are not cached or served to peers.
	CacheOnlyValidatedBlocks bool

	// TxValidator, when non-nil, gates transaction rebroadcasting: only
	// transactions that pass stateless validation are forwarded to peers.
	TxValidator *TxValidator
}

// Conns manages a collection of active peer connections for transaction broadcasting.
// It also maintains a global cache of blocks written to the database.
type Conns struct {
	conns map[string]*conn
	mu    sync.RWMutex

	// blocks tracks blocks written to the database across all peers
	// to avoid duplicate writes and requests.
	blocks *ds.LRU[common.Hash, BlockCache]

	// bodies keeps block bodies out of the database until they have been
	// checked against their header.
	bodies *bodyGate

	// txs caches transactions for serving to peers and duplicate detection
	txs *ds.LRU[common.Hash, *types.Transaction]

	// announcedTxs tracks tx hashes seen in any inbound announcement, so the
	// first-seen transaction event is recorded exactly once (the tx analog of
	// the blocks cache's first-seen check). Separate from txs so it isn't
	// affected by the fetch/serve dedup.
	announcedTxs *ds.LRU[common.Hash, struct{}]

	// knownTxsBloom stores bloom filter options for per-peer known tx tracking
	knownTxsBloom ds.BloomSetOptions
	// knownBlocksMax stores the maximum size for per-peer known block caches
	knownBlocksMax int

	// oldest stores the first block the sensor has seen so when fetching
	// parent blocks, it does not request blocks older than this.
	oldest *ds.Locked[*types.Header]

	// head keeps track of the current head block of the chain.
	head *ds.Locked[NewBlockPacket]

	// Broadcast flags control what gets cached and rebroadcasted
	shouldBroadcastTx          bool
	shouldBroadcastTxHashes    bool
	shouldBroadcastBlocks      bool
	shouldBroadcastBlockHashes bool

	// txBroadcastCh is a buffered channel for async transaction broadcast.
	// closeMu and closed keep EnqueueTxBroadcast from sending on it once Close
	// has closed it: the RPC server keeps serving while the sensor shuts down.
	txBroadcastCh chan types.Transactions
	closeMu       sync.RWMutex
	closed        bool
	// txBatchTimeout is the timeout for batching transactions before broadcast
	txBatchTimeout time.Duration
	// maxTxPacketSize is the target size in bytes for transaction broadcast packets
	maxTxPacketSize int
	// maxQueuedTxs is the maximum number of transactions to queue for announcement
	maxQueuedTxs int

	// validators, when non-nil, is the validator set used to gate block
	// rebroadcasting by signer.
	validators *ValidatorSet

	// cacheOnlyValidated, when true, keeps only validator-signed blocks in the
	// serving cache (unknown-signer blocks are recorded to the database only).
	cacheOnlyValidated bool

	// txValidator, when non-nil, gates transaction rebroadcasting by stateless
	// validity.
	txValidator *TxValidator

	// metrics tracks broadcast-related Prometheus metrics
	metrics *metrics

	// ended holds sessions whose protocol has returned until the p2p server
	// reports why the peer was dropped.
	ended *endedSessions

	// running counts eth protocol connections that haven't finished, including
	// ones still in the status exchange (see WaitForPeers).
	running atomic.Int64

	// stoppingAt is when shutdown began, nil before (see BeginShutdown).
	stoppingAt atomic.Pointer[time.Time]

	// changed wakes WaitForPeers when a connection finishes or a held session
	// gets its drop event.
	changed chan struct{}
}

// setConnsDefaults sets default values for any unset options.
func setConnsDefaults(opts *ConnsOptions) {
	if opts.BroadcastWorkers <= 0 {
		log.Warn().Int("default", 4).Msg("BroadcastWorkers not set, using default")
		opts.BroadcastWorkers = 4
	}
	if opts.TxBatchTimeout <= 0 {
		log.Warn().Dur("default", 500*time.Millisecond).Msg("TxBatchTimeout not set, using default")
		opts.TxBatchTimeout = 500 * time.Millisecond
	}
	if opts.TxBroadcastQueueSize <= 0 {
		log.Warn().Int("default", 100000).Msg("TxBroadcastQueueSize not set, using default")
		opts.TxBroadcastQueueSize = 100_000
	}
	if opts.MaxTxPacketSize <= 0 {
		log.Warn().Int("default", 100*1024).Msg("MaxTxPacketSize not set, using default")
		opts.MaxTxPacketSize = 100 * 1024
	}
	if opts.MaxQueuedTxs <= 0 {
		log.Warn().Int("default", 4096).Msg("MaxQueuedTxs not set, using default")
		opts.MaxQueuedTxs = 4096
	}
}

// NewConns creates a new connection manager with a blocks cache.
func NewConns(opts ConnsOptions) *Conns {
	setConnsDefaults(&opts)

	head := &ds.Locked[NewBlockPacket]{}
	head.Set(opts.Head)

	oldest := &ds.Locked[*types.Header]{}
	oldest.Set(opts.Head.Block.Header())

	c := &Conns{
		conns:                      make(map[string]*conn),
		blocks:                     ds.NewLRU[common.Hash, BlockCache](opts.BlocksCache),
		bodies:                     newBodyGate(bodyGateOptions(opts.BlocksCache)),
		txs:                        ds.NewLRU[common.Hash, *types.Transaction](opts.TxsCache),
		announcedTxs:               ds.NewLRU[common.Hash, struct{}](opts.TxsCache),
		knownTxsBloom:              opts.KnownTxsBloom,
		knownBlocksMax:             opts.KnownBlocksMax,
		oldest:                     oldest,
		head:                       head,
		shouldBroadcastTx:          opts.ShouldBroadcastTx,
		shouldBroadcastTxHashes:    opts.ShouldBroadcastTxHashes,
		shouldBroadcastBlocks:      opts.ShouldBroadcastBlocks,
		shouldBroadcastBlockHashes: opts.ShouldBroadcastBlockHashes,
		txBroadcastCh:              make(chan types.Transactions, opts.TxBroadcastQueueSize),
		txBatchTimeout:             opts.TxBatchTimeout,
		maxTxPacketSize:            opts.MaxTxPacketSize,
		maxQueuedTxs:               opts.MaxQueuedTxs,
		validators:                 opts.ValidatorSet,
		cacheOnlyValidated:         opts.CacheOnlyValidatedBlocks,
		txValidator:                opts.TxValidator,
		metrics:                    newMetrics(),
		ended:                      newEndedSessions(),
		changed:                    make(chan struct{}, 1),
	}

	for i := 0; i < opts.BroadcastWorkers; i++ {
		go c.txBroadcastLoop()
	}

	return c
}

// Add adds a connection to the manager.
func (c *Conns) Add(cn *conn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.conns[cn.node.ID().String()] = cn
	cn.logger.Debug().Msg("Added connection")
}

// Remove removes a connection from the manager when a peer disconnects.
func (c *Conns) Remove(cn *conn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.conns, cn.node.ID().String())
	cn.logger.Debug().Msg("Removed connection")
}

// snapshotPeers returns a copy of current peer connections.
// The caller can safely iterate without holding the lock.
func (c *Conns) snapshotPeers() []*conn {
	c.mu.RLock()
	defer c.mu.RUnlock()

	peers := make([]*conn, 0, len(c.conns))
	for _, cn := range c.conns {
		peers = append(peers, cn)
	}
	return peers
}

// FilterBroadcastableTxs returns the transactions the sensor should forward to
// its peers, along with their hashes, and records the outcome in metrics.
//
// Validation gates amplification only. Callers cache and persist everything they
// receive before calling this, so the sensor keeps observing invalid traffic --
// it just stops passing it on. Returns nil when rebroadcasting is disabled or no
// validator is configured with rebroadcasting on.
func (c *Conns) FilterBroadcastableTxs(txs []*types.Transaction) ([]*types.Transaction, []common.Hash) {
	if (!c.shouldBroadcastTx && !c.shouldBroadcastTxHashes) || len(txs) == 0 {
		return nil, nil
	}

	// tx.Hash() is memoized by go-ethereum, so recomputing hashes here costs
	// nothing beyond the map lookups the callers already pay for.
	hashes := make([]common.Hash, 0, len(txs))
	allHashes := func() ([]*types.Transaction, []common.Hash) {
		for _, tx := range txs {
			hashes = append(hashes, tx.Hash())
		}
		return txs, hashes
	}

	if c.txValidator == nil {
		return allHashes()
	}

	// The head is set at construction from the RPC endpoint and only moves
	// forward, so a nil block here is not reachable in the sensor; fall back to
	// forwarding rather than silently halting broadcast if it ever is.
	head := c.HeadBlock().Block
	if head == nil {
		log.Warn().Msg("No head block, skipping transaction validation")
		return allHashes()
	}
	header := head.Header()

	valid := make([]*types.Transaction, 0, len(txs))
	for _, tx := range txs {
		if err := c.txValidator.Validate(tx, header); err != nil {
			c.metrics.txsValidated.WithLabelValues("rejected").Inc()
			c.metrics.txsRejected.WithLabelValues(RejectReason(err)).Inc()
			log.Debug().
				Err(err).
				Str("hash", tx.Hash().Hex()).
				Msg("Dropped transaction from broadcast")
			continue
		}

		c.metrics.txsValidated.WithLabelValues("accepted").Inc()
		valid = append(valid, tx)
		hashes = append(hashes, tx.Hash())
	}

	return valid, hashes
}

// BroadcastTx broadcasts a single transaction to all connected peers.
// Returns the number of peers the transaction was successfully sent to.
func (c *Conns) BroadcastTx(tx *types.Transaction) int {
	return c.BroadcastTxs(types.Transactions{tx})
}

// BroadcastTxs rebroadcasts transactions received from peers to all connected peers,
// filtering out transactions that each peer already knows about.
// Returns the number of peers the transactions were successfully sent to.
// If broadcast flags are disabled, this is a no-op.
// Note: For RPC-submitted transactions, use EnqueueTxBroadcast instead.
func (c *Conns) BroadcastTxs(txs types.Transactions) int {
	if !c.shouldBroadcastTx || len(txs) == 0 {
		return 0
	}

	// Pre-compute transaction hashes once to avoid redundant Keccak256 computations
	hashes := make([]common.Hash, len(txs))
	txByHash := make(map[common.Hash]*types.Transaction, len(txs))
	for i, tx := range txs {
		h := tx.Hash()
		hashes[i] = h
		txByHash[h] = tx
	}

	peers := c.snapshotPeers()
	if len(peers) == 0 {
		return 0
	}

	// Broadcast concurrently to all peers
	var count atomic.Int32
	var wg sync.WaitGroup

	for _, peer := range peers {
		wg.Go(func() {
			// Filter transactions this peer doesn't know about using batch bloom operation
			unknownHashes := peer.filterUnknownTxHashes(hashes)
			if len(unknownHashes) == 0 {
				return
			}

			// Build transaction list from pre-computed map
			unknownTxs := make(types.Transactions, 0, len(unknownHashes))
			for _, h := range unknownHashes {
				if tx, ok := txByHash[h]; ok {
					unknownTxs = append(unknownTxs, tx)
				}
			}
			if len(unknownTxs) == 0 {
				return
			}

			rawList, err := rlp.EncodeToRawList([]*types.Transaction(unknownTxs))
			if err != nil {
				peer.logger.Debug().Err(err).Msg("Failed to encode transactions")
				return
			}
			packet := &eth.TransactionsPacket{RawList: rawList}
			peer.countMsgSent(packet.Name(), float64(len(unknownTxs)))
			if err := ethp2p.Send(peer.rw, eth.TransactionsMsg, packet); err != nil {
				peer.logger.Debug().Err(err).Msg("Failed to send transactions")
				return
			}

			peer.addKnownTxHashes(unknownHashes)
			count.Add(1)
		})
	}

	wg.Wait()

	finalCount := int(count.Load())
	if finalCount > 0 {
		log.Debug().
			Int("peers", finalCount).
			Int("txs", len(txs)).
			Msg("Broadcasted transactions")
	}

	return finalCount
}

// broadcastTxs sends RPC-submitted transactions to all peers via TransactionsMsg.
// Used by txBroadcastLoop to process transactions from EnqueueTxBroadcast.
func (c *Conns) broadcastTxs(txs types.Transactions, hashes []common.Hash, peers []*conn) {
	rawList, err := rlp.EncodeToRawList([]*types.Transaction(txs))
	if err != nil {
		log.Debug().Err(err).Msg("Failed to encode transactions")
		return
	}
	packet := &eth.TransactionsPacket{RawList: rawList}

	// Pre-encode the entire message once to avoid re-encoding for each peer.
	encodedMsg, err := rlp.EncodeToBytes(packet)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to encode message")
		return
	}
	msgSize := uint32(len(encodedMsg))

	// Cache loop-invariant values
	msgName := packet.Name()
	txCount := float64(len(txs))
	rebroadcasting := c.shouldBroadcastTx || c.shouldBroadcastTxHashes

	for _, peer := range peers {
		go func(peer *conn) {
			peer.countMsgSent(msgName, txCount)

			// Use WriteMsg directly with pre-encoded bytes instead of Send()
			msg := ethp2p.Msg{
				Code:    eth.TransactionsMsg,
				Size:    msgSize,
				Payload: bytes.NewReader(encodedMsg),
			}
			if err := peer.rw.WriteMsg(msg); err != nil {
				c.metrics.sendErrors.Inc()
				peer.logger.Debug().Err(err).Msg("Failed to send transactions")
				return
			}

			// Only track known hashes if rebroadcasting is enabled
			if rebroadcasting {
				peer.addKnownTxHashes(hashes)
			}
		}(peer)
	}
}

// txBroadcastLoop is the worker that drains the broadcast channel and sends
// transactions to all peers, batching up to max packet size per iteration.
func (c *Conns) txBroadcastLoop() {
	for {
		batch, hashes := c.pullTxBatch()
		if batch == nil {
			return
		}

		c.metrics.queueDepth.Set(float64(len(c.txBroadcastCh)))
		c.metrics.batchSize.Observe(float64(len(batch)))

		peers := c.snapshotPeers()
		if len(peers) == 0 {
			continue
		}

		c.broadcastTxs(batch, hashes, peers)

		log.Info().
			Int("txs", len(batch)).
			Int("peers", len(peers)).
			Msg("Broadcasted transaction batch")
	}
}

// pullTxBatch pulls transactions from the channel up to maxTxPacketSize.
// Returns nil, nil when the channel is closed.
func (c *Conns) pullTxBatch() (types.Transactions, []common.Hash) {
	// Block for first item
	txs, ok := <-c.txBroadcastCh
	if !ok {
		return nil, nil
	}

	// Pre-allocate with initial capacity
	batch := make(types.Transactions, 0, len(txs))
	hashes := make([]common.Hash, 0, len(txs))
	var batchSize uint64

	// Add transactions from first receive
	for _, tx := range txs {
		batch = append(batch, tx)
		hashes = append(hashes, tx.Hash())
		batchSize += tx.Size()
	}

	// Drain more until max size or timeout
	timer := time.NewTimer(c.txBatchTimeout)
	defer timer.Stop()

	for batchSize < uint64(c.maxTxPacketSize) {
		select {
		case txs, ok := <-c.txBroadcastCh:
			if !ok {
				return batch, hashes
			}
			for _, tx := range txs {
				batch = append(batch, tx)
				hashes = append(hashes, tx.Hash())
				batchSize += tx.Size()
			}
		case <-timer.C:
			return batch, hashes
		}
	}

	return batch, hashes
}

// EnqueueTxBroadcast adds transactions to the broadcast channel for async sending.
func (c *Conns) EnqueueTxBroadcast(txs types.Transactions) {
	c.closeMu.RLock()
	defer c.closeMu.RUnlock()
	if c.closed {
		return
	}
	c.txBroadcastCh <- txs
}

// Close stops the broadcast worker. Transactions enqueued afterwards are
// dropped.
func (c *Conns) Close() {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	close(c.txBroadcastCh)
}

// BroadcastTxHashes enqueues transaction hashes to per-peer broadcast queues.
// Each peer has a dedicated goroutine that drains the queue and batches sends.
// Returns the number of peers the hashes were enqueued to.
// If broadcast flags are disabled, this is a no-op.
func (c *Conns) BroadcastTxHashes(hashes []common.Hash) int {
	if !c.shouldBroadcastTxHashes || len(hashes) == 0 {
		return 0
	}

	// Copy peers to avoid holding lock during sends
	c.mu.RLock()
	peers := make([]*conn, 0, len(c.conns))
	for _, cn := range c.conns {
		if cn.txAnnounce != nil {
			peers = append(peers, cn)
		}
	}
	c.mu.RUnlock()

	count := 0
	for _, cn := range peers {
		// Block until announcement loop is ready or peer closes (matches Bor)
		select {
		case cn.txAnnounce <- hashes:
			count++
		case <-cn.closeCh:
			// Peer closing, skip
		}
	}

	return count
}

// BroadcastBlock broadcasts a full block to peers that don't already know
// about it and returns the number of peers the block was successfully sent to.
// The block is sent as its header and body, the body exactly as cached: a
// types.Block cannot hold Bor state-sync transactions, so re-encoding one would
// send a body that does not match its header. If broadcast flags are disabled,
// this is a no-op.
func (c *Conns) BroadcastBlock(block *types.Block, body *eth.BlockBody, td *big.Int) int {
	if !c.shouldBroadcastBlocks || block == nil || body == nil {
		return 0
	}

	hash := block.Hash()

	peers := c.snapshotPeers()
	if len(peers) == 0 {
		return 0
	}

	// Broadcast concurrently to all peers
	var count atomic.Int32
	var wg sync.WaitGroup

	for _, peer := range peers {
		wg.Go(func() {
			if peer.hasKnownBlock(hash) {
				return
			}

			packet := newBlockFromBody(block.Header(), body, td)
			peer.countMsgSent((*NewBlockPacket)(nil).Name(), 1)
			if err := ethp2p.Send(peer.rw, eth.NewBlockMsg, packet); err != nil {
				peer.logger.Debug().Err(err).Uint64("number", block.Number().Uint64()).Msg("Failed to send block")
				return
			}

			peer.addKnownBlock(hash)
			count.Add(1)
		})
	}

	wg.Wait()

	finalCount := int(count.Load())
	if finalCount > 0 {
		log.Debug().
			Int("peers", finalCount).
			Uint64("number", block.NumberU64()).
			Msg("Broadcasted block")
	}

	return finalCount
}

// BroadcastBlockHashes enqueues block hashes to per-peer broadcast queues.
// Each peer has a dedicated goroutine that drains the queue and sends.
// Returns the number of peers the hashes were enqueued to.
// If broadcast flags are disabled, this is a no-op.
func (c *Conns) BroadcastBlockHashes(hashes []common.Hash, numbers []uint64) int {
	if !c.shouldBroadcastBlockHashes || len(hashes) == 0 || len(hashes) != len(numbers) {
		return 0
	}

	// Build packet once, share across all peers
	packet := make(NewBlockHashesPacket, len(hashes))
	for i := range hashes {
		packet[i].Hash = hashes[i]
		packet[i].Number = numbers[i]
	}

	c.mu.RLock()
	defer c.mu.RUnlock()

	count := 0
	for _, cn := range c.conns {
		if cn.blockAnnounce == nil {
			continue
		}
		// Non-blocking send, drop if queue full (matches Bor)
		select {
		case cn.blockAnnounce <- packet:
			count++
		default:
		}
	}

	return count
}

// ValidatesSigners reports whether block signer validation is enabled (i.e. a
// validator set is configured). When false, blocks are rebroadcast without
// checking the signer.
func (c *Conns) ValidatesSigners() bool {
	return c.validators != nil
}

// ShouldCachePayload reports whether a block whose signer-known status is
// `known` should have its header/body retained in the serving cache. When
// cache-only-validated is disabled, all blocks are cached. When enabled, only
// blocks with a known validator signer are cached; unknown-signer blocks are
// recorded to the database only.
func (c *Conns) ShouldCachePayload(known bool) bool {
	return !c.cacheOnlyValidated || known
}

// RecoverSigner recovers the block signer from the header and reports whether
// it is the signer of a known validator. When signer validation is disabled
// (no validator set configured) it returns (zero address, true, nil) so all
// blocks are eligible for rebroadcast. If the signature cannot be recovered it
// returns (zero address, false, err). The recovered address is returned so
// callers can log it when a block is not rebroadcast.
func (c *Conns) RecoverSigner(header *types.Header) (common.Address, bool, error) {
	if c.validators == nil {
		return common.Address{}, true, nil
	}

	sig, err := util.Ecrecover(header)
	if err != nil {
		return common.Address{}, false, err
	}

	addr := common.BytesToAddress(sig)
	return addr, c.validators.HasSigner(addr), nil
}

// Nodes returns all currently connected peer nodes.
func (c *Conns) Nodes() []*enode.Node {
	c.mu.RLock()
	defer c.mu.RUnlock()

	nodes := make([]*enode.Node, 0, len(c.conns))
	for _, cn := range c.conns {
		nodes = append(nodes, cn.node)
	}

	return nodes
}

// PeerConnectedAt returns the connection time for a peer by their ID.
// Returns zero time if the peer is not found.
func (c *Conns) PeerConnectedAt(peerID string) time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if cn, ok := c.conns[peerID]; ok {
		return cn.connectedAt
	}

	return time.Time{}
}

// AddTxs adds multiple transactions to the shared cache in a single lock operation.
// Returns the computed hashes for reuse by the caller.
func (c *Conns) AddTxs(txs []*types.Transaction) []common.Hash {
	if len(txs) == 0 {
		return nil
	}
	hashes := make([]common.Hash, len(txs))
	for i, tx := range txs {
		hashes[i] = tx.Hash()
	}
	c.txs.AddBatch(hashes, txs)
	return hashes
}

// GetTx retrieves a transaction from the shared cache and updates LRU ordering.
func (c *Conns) GetTx(hash common.Hash) (*types.Transaction, bool) {
	return c.txs.Get(hash)
}

// PeekTxs retrieves multiple transactions from the shared cache without updating LRU ordering.
// Uses a single read lock for better concurrency when LRU ordering is not needed.
func (c *Conns) PeekTxs(hashes []common.Hash) []*types.Transaction {
	return c.txs.PeekMany(hashes)
}

// PeekTxsWithHashes retrieves multiple transactions with their hashes from the cache.
// Returns parallel slices of found hashes and transactions. Uses a single read lock.
func (c *Conns) PeekTxsWithHashes(hashes []common.Hash) ([]common.Hash, []*types.Transaction) {
	return c.txs.PeekManyWithKeys(hashes)
}

// FilterUnknownTxHashes returns only the hashes that are NOT in the transaction cache.
// Uses a single read lock for efficient batch checking.
func (c *Conns) FilterUnknownTxHashes(hashes []common.Hash) []common.Hash {
	return c.txs.FilterMissing(hashes)
}

// MarkTxSeen records that a tx hash was seen in an inbound announcement and
// reports whether this is the first time (across all peers). Used to write the
// first-seen transaction event exactly once.
func (c *Conns) MarkTxSeen(hash common.Hash) (firstSeen bool) {
	existed := c.announcedTxs.Update(hash, func(v struct{}) struct{} { return v })
	return !existed
}

// Blocks returns the global blocks cache.
func (c *Conns) Blocks() *ds.LRU[common.Hash, BlockCache] {
	return c.blocks
}

// OldestBlock returns the oldest block the sensor will fetch parents for.
// This is set once at initialization to the head block and acts as a floor
// to prevent the sensor from crawling backwards indefinitely.
func (c *Conns) OldestBlock() *types.Header {
	return c.oldest.Get()
}

// HeadBlock returns the current head block packet.
func (c *Conns) HeadBlock() NewBlockPacket {
	return c.head.Get()
}

// headAdvances reports whether packet should replace current as the head.
// Shared by UpdateHeadBlock's pre-check and its committing update so the two
// cannot drift apart.
func headAdvances(current, packet NewBlockPacket) bool {
	return current.Block == nil ||
		(packet.Block.NumberU64() > current.Block.NumberU64() && packet.TD.Cmp(current.TD) == 1)
}

// UpdateHeadBlock updates the head block if the provided block is newer and,
// when a validator set is configured, signed by a known validator.
// Returns true if the head block was updated, false otherwise.
//
// THE SIGNER CHECK IS LOAD-BEARING, not bookkeeping. The head is peer-supplied:
// a NewBlock carries its own header and total difficulty, and nothing but this
// check stops a peer from declaring one. It is read by the status handshake, the
// gas price oracle, and the transaction validator -- which reads the header's
// base fee and gas limit -- so a peer that could set the head could also set a
// base fee of 1e30 and have every honest transaction rejected as
// fee_cap_below_basefee. Paired with an unbeatable total difficulty, no later
// block could take the head back and rebroadcasting would stay dead until
// restart: the feature that exists to stop amplification would become a
// one-packet kill switch for it.
//
// With no validator set configured RecoverSigner reports every block as known,
// so chains without one behave exactly as before.
func (c *Conns) UpdateHeadBlock(packet NewBlockPacket) bool {
	if packet.Block == nil {
		return false
	}

	// Compare before recovering. This runs once per peer per block -- thousands
	// of times per block at fleet --max-peers -- while the signature recovery
	// below is orders of magnitude more expensive than the comparison and is only
	// meaningful for a block that would actually advance the head. The update
	// below re-checks under the write lock, so a head that moves in between is
	// caught there rather than here.
	if !headAdvances(c.head.Get(), packet) {
		return false
	}

	if signer, known, err := c.RecoverSigner(packet.Block.Header()); !known {
		log.Debug().
			Str("hash", packet.Block.Hash().Hex()).
			Uint64("number", packet.Block.NumberU64()).
			Str("td", packet.TD.String()).
			Str("signer", signer.Hex()).
			AnErr("recover_err", err).
			Msg("Not advancing head, block signer not in validator set")
		return false
	}

	return c.head.Update(func(current NewBlockPacket) (NewBlockPacket, bool) {
		if headAdvances(current, packet) {
			return packet, true
		}
		return current, false
	})
}

// GetPeerMessages returns a snapshot of message counts for a specific peer.
// Returns nil if the peer is not found.
func (c *Conns) GetPeerMessages(peerID string) *PeerMessageCounts {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if cn, ok := c.conns[peerID]; ok {
		msgs := cn.messages.Load()
		return &msgs
	}

	return nil
}

// GetPeerName returns the fullname (client identifier) for a specific peer.
// Returns empty string if the peer is not found.
func (c *Conns) GetPeerName(peerID string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if cn, ok := c.conns[peerID]; ok {
		return cn.peer.Fullname()
	}

	return ""
}

// GetBlockByNumber iterates through the cache to find a block by its number.
// Returns the hash, block cache, and true if found; empty values and false otherwise.
func (c *Conns) GetBlockByNumber(number uint64) (common.Hash, BlockCache, bool) {
	for _, hash := range c.blocks.Keys() {
		if cache, ok := c.blocks.Peek(hash); ok && cache.Header != nil {
			if cache.Header.Number.Uint64() == number {
				return hash, cache, true
			}
		}
	}
	return common.Hash{}, BlockCache{}, false
}

// GetPeerVersion returns the negotiated eth protocol version for a specific peer.
// Returns 0 if the peer is not found.
func (c *Conns) GetPeerVersion(peerID string) uint {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if cn, ok := c.conns[peerID]; ok {
		return cn.version
	}

	return 0
}

// GetPeerLatestBlock returns the latest block hash and number for a peer.
// Returns zero hash and 0 if the peer is not found or no block has been received.
func (c *Conns) GetPeerLatestBlock(peerID string) (common.Hash, uint64) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if cn, ok := c.conns[peerID]; ok {
		info := cn.latestBlock.Get()
		return info.Hash, info.Number
	}

	return common.Hash{}, 0
}
