package database

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/0xPolygon/polygon-cli/p2p/bortx"
	"github.com/0xPolygon/polygon-cli/util"
	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	lru "github.com/hashicorp/golang-lru"
	"github.com/rs/zerolog/log"
)

// Default batching parameters. Write* calls only enqueue rows; a background
// goroutine flushes them in batches, since ClickHouse prefers large, infrequent
// inserts. Buffers are fixed-size and drop-on-full so a slow database can never
// stall the sensor or exhaust memory.
const (
	// DefaultClickHouseFlushInterval is how often each batcher flushes when its
	// batch is not yet full. It was 1s, which with seven sensors meant ~5 inserts a
	// second per table of 1 to a few hundred rows each; every insert is a new part,
	// and merging those parts back together was most of the ClickHouse VM's CPU.
	// Rows reach ClickHouse up to this much later; HasBlock also checks
	// pendingBlocks, so the sensor's own backfill check is unaffected.
	DefaultClickHouseFlushInterval = 5 * time.Second
	chFlushTimeout                 = 30 * time.Second
	// chMaxFlushAttempts bounds attempts at a failed batch insert. Each retry
	// is immediate and takes the next pooled (or a new) connection, so it can
	// recover from a stale connection or a transient error, though several
	// stale pooled connections can use up every attempt. Each attempt can take
	// up to chFlushTimeout, so a hung server can hold a flush for minutes.
	chMaxFlushAttempts = 3
	chBlockBatch       = 5000
	chBlockBodyBatch   = 5000
	chBlockTxBatch     = 20000
	chBlockEventBatch  = 50000
	chTxBatch          = 20000
	chTxEventBatch     = 50000
	chPeerBatch        = 2000
	// A flush writes about 8 rows per connected peer (one per message type and
	// direction seen in the window), so one batch holds several flushes of a
	// sensor at its default peer limit.
	chPeerMessageBatch = 50000
	chPeerSessionBatch = 2000
	// One row per peer snapshot, so a batch is never close to full.
	chSensorBatch = 100
	// How often to restate that the backend is unreachable.
	chUnavailableWarnInterval = 1 * time.Minute
	// chHasBlockTimeout bounds the HasBlock point lookup. It runs synchronously in
	// the per-peer message loop, so without a deadline an unreachable backend would
	// stall that peer for the pool's dial timeout on every block. An indexed lookup
	// against a healthy backend is far below this.
	chHasBlockTimeout = 2 * time.Second
	// chPendingBlocks bounds the set of recently enqueued block hashes HasBlock
	// consults. It only needs to span one flush interval, a handful of blocks plus
	// any parents backfilled in that time.
	chPendingBlocks = 1024
)

// Event sources, so consumers can tell a hash announcement from a delivered
// header or body.
const (
	srcHashAnnounce   = "hash_announce"
	srcNewBlock       = "new_block"
	srcHeader         = "header"
	srcHeaderBackfill = "header_backfill"
	srcBody           = "body"
	srcFullTx         = "full_tx"
)

// ClickHouse implements the Database interface backed by a ClickHouse cluster.
// The table definitions live in clickhouse_schema.sql, in the sensor-network-tools
// and polygon-infrastructure repos rather than here.
//
// The schema separates content-addressed facts from observations and this writer
// matches it: every row written to a fact table (blocks, block_bodies, block_txs,
// transactions) is complete and a pure function of its hash, so two sensors emit
// byte-identical rows and no write can partially overwrite another. Everything
// observational goes to the event streams.
type ClickHouse struct {
	conn                             driver.Conn
	sensorID                         string
	chainID                          *big.Int
	maxConcurrency                   int
	shouldWriteBlocks                bool
	shouldWriteBlockEvents           bool
	shouldWriteFirstBlockEvent       bool
	shouldWriteTransactions          bool
	shouldWriteTransactionEvents     bool
	shouldWriteFirstTransactionEvent bool
	shouldWritePeers                 bool
	shouldWritePeerMessages          bool
	shouldWritePeerSessions          bool
	shouldWriteSensor                bool
	flushInterval                    time.Duration

	// pendingBlocks holds hashes of recently enqueued block rows. A row sits in its
	// batcher for up to flushInterval before ClickHouse can see it, and without this
	// HasBlock would report a just-written parent as missing and trigger a needless
	// backfill. Entries outlive the flush, which is harmless: the row is stored by
	// then, or its insert failed after retries and the block is lost either way.
	pendingBlocks *lru.Cache

	blocks      *rowBatcher[chBlock]
	blockBodies *rowBatcher[chBlockBody]
	blockTD     *rowBatcher[chBlockTD]
	blockTxs    *rowBatcher[chBlockTx]
	blockEvt    *rowBatcher[chBlockEvent]
	txs         *rowBatcher[chTx]
	txEvt       *rowBatcher[chTxEvent]
	peers       *rowBatcher[chPeerSnapshot]
	peerMsgs    *rowBatcher[chPeerMessages]
	sessions    *rowBatcher[PeerSession]
	sensor      *rowBatcher[SensorInfo]

	// discarded approximates the rows dropped because the backend was never
	// reachable, so the periodic warning can say roughly how much has been lost. It
	// previously counted HasBlock calls instead, which made it read 0 forever in
	// exactly the configurations where everything was being dropped.
	//
	// Approximate in one direction on purpose: the nil-connection check precedes
	// each method's flag gates, because with no connection the flags are moot -- so
	// a fleet running --write-peers=false still counts the peer rows it would not
	// have written. Erring toward over-reporting a dead backend is the right way
	// round; the number is a magnitude for an operator, not an accounting figure.
	discarded atomic.Uint64

	// cancel stops the batcher goroutines; wg tracks them so Close can wait for
	// their final drain flush before the connection is closed.
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// ClickHouseOptions is used when creating a NewClickHouse.
type ClickHouseOptions struct {
	DSN                              string
	SensorID                         string
	ChainID                          uint64
	MaxConcurrency                   int
	ShouldWriteBlocks                bool
	ShouldWriteBlockEvents           bool
	ShouldWriteFirstBlockEvent       bool
	ShouldWriteTransactions          bool
	ShouldWriteTransactionEvents     bool
	ShouldWriteFirstTransactionEvent bool
	ShouldWritePeers                 bool
	ShouldWritePeerMessages          bool
	ShouldWritePeerSessions          bool
	ShouldWriteSensor                bool
	// FlushInterval is how often batchers flush a partial batch. Zero means
	// DefaultClickHouseFlushInterval.
	FlushInterval time.Duration
}

// NewClickHouse connects to ClickHouse, verifies connectivity, and starts the
// background batch flushers. Callers should defer Close to drain buffered rows
// on shutdown. If the connection cannot be established the returned Database
// no-ops all writes so the sensor keeps running.
func NewClickHouse(ctx context.Context, opts ClickHouseOptions) Database {
	c := &ClickHouse{
		sensorID:                         opts.SensorID,
		chainID:                          new(big.Int).SetUint64(opts.ChainID),
		maxConcurrency:                   opts.MaxConcurrency,
		shouldWriteBlocks:                opts.ShouldWriteBlocks,
		shouldWriteBlockEvents:           opts.ShouldWriteBlockEvents,
		shouldWriteFirstBlockEvent:       opts.ShouldWriteFirstBlockEvent,
		shouldWriteTransactions:          opts.ShouldWriteTransactions,
		shouldWriteTransactionEvents:     opts.ShouldWriteTransactionEvents,
		shouldWriteFirstTransactionEvent: opts.ShouldWriteFirstTransactionEvent,
		shouldWritePeers:                 opts.ShouldWritePeers,
		shouldWritePeerMessages:          opts.ShouldWritePeerMessages,
		shouldWritePeerSessions:          opts.ShouldWritePeerSessions,
		shouldWriteSensor:                opts.ShouldWriteSensor,
		flushInterval:                    opts.FlushInterval,
	}
	if c.flushInterval <= 0 {
		c.flushInterval = DefaultClickHouseFlushInterval
	}
	// lru.New only errors on a non-positive size.
	c.pendingBlocks, _ = lru.New(chPendingBlocks)

	conn, err := connectClickHouse(ctx, opts.DSN)
	if err != nil {
		// The sensor keeps running so a database outage does not take down a vantage
		// point, but that degradation used to be invisible: one error at startup and
		// then every write silently discarded, while the sensor peered, tracked the
		// head and looked entirely healthy. That is exactly what a ClickHouse auth
		// failure did -- two sensors ran for an hour writing nothing.
		//
		// So keep saying so. Only a malformed DSN reaches this branch now; a backend
		// that is merely unreachable keeps its connection and reports per flush. Either
		// way the failure stays in the logs for as long as it lasts, rather than only
		// in the line that scrolled past at boot.
		log.Error().Err(err).Msg("Could not initialize ClickHouse connection; ALL WRITES WILL BE DISCARDED")
		// Its own cancel, stored on c, so Close stops it. Without this Close waits on
		// a goroutine nothing can stop -- the same defect as the batchers inheriting
		// the caller's context, and it hangs shutdown rather than losing rows.
		wctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		c.cancel = cancel
		c.startUnavailableWarning(wctx)
		return c
	}
	c.conn = conn

	// The batchers must outlive the caller's context, so their own cancellation is
	// detached from it -- context.WithCancel(ctx) would inherit it and defeat the
	// point. The sensor shuts down on signal-context cancellation and only stops
	// serving peers afterwards, so an inherited context makes the batchers drain
	// and exit while peers are still writing; those rows land in the buffered
	// channel with no reader, are never flushed, and are not counted as dropped,
	// so the loss is silent. Close is the only thing that may stop them.
	bctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	c.cancel = cancel
	c.startBatchers(bctx)

	return c
}

// Close stops the batcher goroutines, waits for their final drain flush to
// complete, and closes the connection. It is safe to call on a no-op instance
// (connection never established).
func (c *ClickHouse) Close() error {
	if c.cancel != nil {
		c.cancel()
	}
	c.wg.Wait()
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

// connectClickHouse parses the DSN and opens a connection. It pings only to
// surface an unreachable backend in the logs; the ping result does not gate the
// returned connection, so a nil error does not mean ClickHouse is reachable.
func connectClickHouse(ctx context.Context, dsn string) (driver.Conn, error) {
	conn, err := openClickHouse(dsn)
	if err != nil {
		return nil, err
	}

	// Diagnostic, not fatal. Open does no I/O -- the pool dials lazily and replaces
	// broken connections, and every flush already retries (newInsertBatcher) -- so a
	// backend that is not up *yet* recovers once it is. Failing here instead returns
	// a no-op instance that nothing reconnects, which discarded every row when the
	// sensors started before ClickHouse finished binding.
	if err := conn.Ping(ctx); err != nil {
		log.Warn().Err(err).
			Msg("Could not ping ClickHouse at startup; continuing, the connection pool will retry on first write")
	}
	return conn, nil
}

// openClickHouse parses dsn, applies the writer defaults it omits, and opens a
// connection pool. Open does no I/O, so the pool is not known to be reachable.
func openClickHouse(dsn string) (driver.Conn, error) {
	chOpts, err := clickhouse.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("could not parse ClickHouse DSN: %w", err)
	}

	// Defaults for the sensor's writer when the DSN omits them: LZ4 compression
	// is a network win on the wide blocks table, and the pool is sized for the
	// concurrent per-table flushers plus the occasional query. ClickHouseNodeList
	// uses them too; one query needs no more.
	if chOpts.Compression == nil {
		chOpts.Compression = &clickhouse.Compression{Method: clickhouse.CompressionLZ4}
	}
	if chOpts.MaxIdleConns == 0 {
		chOpts.MaxIdleConns = 10
	}
	if chOpts.MaxOpenConns == 0 {
		chOpts.MaxOpenConns = 20
	}
	// The driver's 30s default would consume a whole chFlushTimeout window on a
	// single dial against a down backend, and it is the ceiling on how long any
	// operation waits for a fresh pool connection. Every caller would rather fail
	// fast: flushes retry on the next tick, HasBlock degrades to true, and
	// ClickHouseNodeList reports the error.
	if chOpts.DialTimeout == 0 {
		chOpts.DialTimeout = 5 * time.Second
	}

	conn, err := clickhouse.Open(chOpts)
	if err != nil {
		return nil, fmt.Errorf("could not connect to ClickHouse: %w", err)
	}
	return conn, nil
}

// startBatchers creates the background row batchers, one per target table. Each
// batcher's append closure maps a row to its column values; the batch/flush/error
// handling lives in newInsertBatcher.
func (c *ClickHouse) startBatchers(ctx context.Context) {
	c.blocks = newInsertBatcher(ctx, c, "blocks", chBlockBatch,
		"INSERT INTO blocks (number, hash, parent_hash, block_time, signer, coinbase, difficulty, gas_used, gas_limit, base_fee, uncle_hash, state_root, tx_root, receipt_root, logs_bloom, extra_data, mix_digest, nonce)",
		func(b driver.Batch, r chBlock) error {
			return b.Append(r.number, r.hash, r.parentHash, r.blockTime, r.signer, r.coinbase, r.difficulty, r.gasUsed, r.gasLimit, r.baseFee, r.uncleHash, r.stateRoot, r.txRoot, r.receiptRoot, r.logsBloom, r.extraData, r.mixDigest, r.nonce)
		})
	c.blockBodies = newInsertBatcher(ctx, c, "block_bodies", chBlockBodyBatch,
		"INSERT INTO block_bodies (hash, tx_count, uncle_count, uncles)",
		func(b driver.Batch, r chBlockBody) error {
			return b.Append(r.hash, r.txCount, r.uncleCount, r.uncles)
		})
	c.blockTD = newInsertBatcher(ctx, c, "block_total_difficulty", chBlockBodyBatch,
		"INSERT INTO block_total_difficulty (hash, total_difficulty)",
		func(b driver.Batch, r chBlockTD) error {
			return b.Append(r.hash, r.totalDifficulty)
		})
	c.blockTxs = newInsertBatcher(ctx, c, "block_txs", chBlockTxBatch,
		"INSERT INTO block_txs (block_hash, tx_index, tx_hash, seen_date)",
		func(b driver.Batch, r chBlockTx) error {
			return b.Append(r.blockHash, r.txIndex, r.txHash, r.seenDate)
		})
	c.blockEvt = newInsertBatcher(ctx, c, "block_events", chBlockEventBatch,
		"INSERT INTO block_events (block_number, block_hash, sensor_id, node_id, source, seen_at, total_difficulty)",
		func(b driver.Batch, r chBlockEvent) error {
			return b.Append(r.blockNumber, r.blockHash, c.sensorID, r.nodeID, r.source, r.seenAt, r.totalDifficulty)
		})
	c.txs = newInsertBatcher(ctx, c, "transactions", chTxBatch,
		"INSERT INTO transactions (hash, from_address, to_address, value, gas, gas_price, gas_fee_cap, gas_tip_cap, nonce, tx_type, chain_id, input_selector, input_size, access_list_size, blob_count, auth_list_size, seen_date)",
		func(b driver.Batch, r chTx) error {
			return b.Append(r.hash, r.from, r.to, r.value, r.gas, r.gasPrice, r.gasFeeCap, r.gasTipCap, r.nonce, r.txType, r.chainID, r.inputSelector, r.inputSize, r.accessListSize, r.blobCount, r.authListSize, r.seenDate)
		})
	c.txEvt = newInsertBatcher(ctx, c, "tx_events", chTxEventBatch,
		"INSERT INTO tx_events (tx_hash, sensor_id, node_id, source, seen_at)",
		func(b driver.Batch, r chTxEvent) error {
			return b.Append(r.txHash, c.sensorID, r.nodeID, r.source, r.seenAt)
		})
	c.peers = newInsertBatcher(ctx, c, "peers", chPeerBatch,
		"INSERT INTO peers (sensor_id, node_id, name, url, caps, seen_at)",
		func(b driver.Batch, r chPeerSnapshot) error {
			return b.Append(c.sensorID, r.nodeID, r.name, r.url, r.caps, r.seenAt)
		})
	// The peer traffic batchers are off by default and their buffers are large,
	// so they are only created when their writes are on; the Write methods return
	// before touching them otherwise.
	if c.shouldWritePeerMessages {
		c.peerMsgs = newInsertBatcher(ctx, c, "peer_messages", chPeerMessageBatch,
			"INSERT INTO peer_messages (sensor_id, node_id, window_start, window_end, direction, msg, messages, packets, bytes)",
			func(b driver.Batch, r chPeerMessages) error {
				return b.Append(c.sensorID, r.nodeID, r.start, r.end, r.key.Direction, r.key.Name,
					r.counts.Messages, r.counts.Packets, r.counts.Bytes)
			})
	}
	if c.shouldWritePeerSessions {
		c.sessions = newInsertBatcher(ctx, c, "peer_sessions", chPeerSessionBatch,
			"INSERT INTO peer_sessions (sensor_id, node_id, name, url, inbound, eth_version, connected_at, disconnected_at, initiator, reason)",
			func(b driver.Batch, r PeerSession) error {
				return b.Append(c.sensorID, r.NodeID, r.Name, r.URL, r.Inbound, uint8(r.EthVersion),
					r.ConnectedAt, r.DisconnectedAt, r.Initiator, r.Reason)
			})
	}
	if c.shouldWriteSensor {
		c.sensor = newInsertBatcher(ctx, c, "sensors", chSensorBatch,
			"INSERT INTO sensors (sensor_id, node_id, url, version, network_id, started_at, seen_at)",
			func(b driver.Batch, r SensorInfo) error {
				return b.Append(c.sensorID, r.NodeID, r.URL, r.Version, r.NetworkID, r.StartedAt, r.SeenAt)
			})
	}
}

// newInsertBatcher wraps newRowBatcher with the common flush behaviour: prepare
// the INSERT, append rows, send, retrying transient failures. Only appendRow
// varies per table.
func newInsertBatcher[T any](ctx context.Context, c *ClickHouse, name string, maxRows int, query string, appendRow func(driver.Batch, T) error) *rowBatcher[T] {
	return newRowBatcher(ctx, &c.wg, name, maxRows, c.flushInterval, func(rows []T) error {
		var err error
		for attempt := 1; attempt <= chMaxFlushAttempts; attempt++ {
			if err = flushBatch(c.conn, query, rows, appendRow); err == nil {
				return nil
			}
			if attempt < chMaxFlushAttempts {
				log.Warn().Err(err).Str("table", name).Int("attempt", attempt).Int("rows", len(rows)).
					Msg("ClickHouse batch insert failed; retrying")
			}
		}
		return err
	})
}

// flushBatch prepares, fills, and sends a single INSERT. It runs on a detached,
// time-bounded context so a flush triggered during shutdown (parent context
// already cancelled) still completes.
func flushBatch[T any](conn driver.Conn, query string, rows []T, appendRow func(driver.Batch, T) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), chFlushTimeout)
	defer cancel()

	b, err := conn.PrepareBatch(ctx, query)
	if err != nil {
		return fmt.Errorf("prepare batch: %w", err)
	}
	for _, r := range rows {
		if err := appendRow(b, r); err != nil {
			return fmt.Errorf("append row: %w", err)
		}
	}
	if err := b.Send(); err != nil {
		return fmt.Errorf("send batch: %w", err)
	}
	return nil
}

// --- row types -------------------------------------------------------------

// chBlock is a header row. Every field is derived from the header itself, so any
// two sensors that see this hash produce an identical row. Nothing observational
// (which sensor, when, how it was learned) belongs here -- see chBlockEvent.
type chBlock struct {
	number      uint64
	hash        string
	parentHash  string
	blockTime   time.Time
	signer      string
	coinbase    string
	difficulty  uint64
	gasUsed     uint64
	gasLimit    uint64
	baseFee     *big.Int
	uncleHash   string
	stateRoot   string
	txRoot      string
	receiptRoot string
	logsBloom   []byte
	extraData   []byte
	mixDigest   string
	nonce       uint64
}

// chBlockBody holds the facts a header cannot carry. Written only when a body or
// a full block is actually delivered, which is what keeps the header path from
// having to invent a tx_count.
type chBlockBody struct {
	hash       string
	txCount    uint32
	uncleCount uint16
	uncles     []string
}

// chBlockTD is the announced total difficulty, which only a NewBlock carries. It
// is a separate table rather than a blocks column because the header path does not
// know it and would have to write 0, letting a header clobber a real value.
type chBlockTD struct {
	hash            string
	totalDifficulty *big.Int
}

type chBlockTx struct {
	blockHash string
	txIndex   uint32
	txHash    string
	seenDate  time.Time
}

type chBlockEvent struct {
	blockNumber     uint64
	blockHash       string
	nodeID          string
	source          string
	seenAt          time.Time
	totalDifficulty *big.Int
}

type chTx struct {
	hash           string
	from           string
	to             string
	value          *big.Int
	gas            uint64
	gasPrice       *big.Int
	gasFeeCap      *big.Int
	gasTipCap      *big.Int
	nonce          uint64
	txType         uint8
	chainID        uint64
	inputSelector  string
	inputSize      uint32
	accessListSize uint16
	blobCount      uint8
	authListSize   uint8
	seenDate       time.Time
}

type chTxEvent struct {
	txHash string
	nodeID string
	source string
	seenAt time.Time
}

type chPeerSnapshot struct {
	nodeID string
	name   string
	url    string
	caps   []string
	seenAt time.Time
}

// chPeerMessages is one (direction, msg) row of a peer's traffic window.
type chPeerMessages struct {
	nodeID string
	start  time.Time
	end    time.Time
	key    PeerMessageKey
	counts MessageCounts
}

// --- Database interface ----------------------------------------------------

// recordsBlockEvents reports whether block_events should be written at all.
//
// The provenance sources -- new_block, header, header_backfill, body -- are about
// one row per block per sensor, measured at 2.8 MB/day across the mainnet fleet, so
// they follow this rather than shouldWriteBlockEvents. That flag exists to bound the
// hash_announce firehose, which is ~52 rows per block per sensor and scales with
// peer count. Gating provenance behind it meant the production config
// (write_block_events=false, write_first_block_event=true) silently recorded no
// total_difficulty, no header timing and no header_backfill marker at all.
func (c *ClickHouse) recordsBlockEvents() bool {
	return c.shouldWriteBlockEvents || c.shouldWriteFirstBlockEvent
}

// recordsTxEvents is the transaction mirror of recordsBlockEvents. full_tx is a
// delivered transaction body -- about 2 rows per transaction per sensor, since the
// sensor's LRU filters repeats, measured at 4.5 GiB over the 14-day TTL for the
// mainnet fleet. hash_announce by contrast is 8+ rows per transaction per sensor and
// climbs with peer count, which is what shouldWriteTransactionEvents exists to bound.
func (c *ClickHouse) recordsTxEvents() bool {
	return c.shouldWriteTransactionEvents || c.shouldWriteFirstTransactionEvent
}

func (c *ClickHouse) WriteBlock(ctx context.Context, peer *enode.Node, block *types.Block, txs *bortx.Body, td *big.Int, tfs time.Time) {
	if c.conn == nil {
		// The same rows the writes below would produce: the event; blocks,
		// block_bodies, block_total_difficulty and one block_txs row per
		// transaction; and one transactions row per transaction that is not a Bor
		// state-sync one.
		var n uint64
		if c.recordsBlockEvents() && peer != nil {
			n++
		}
		if c.shouldWriteBlocks {
			n += 2 + uint64(len(txs.Hashes))
			if td != nil && td.Sign() > 0 {
				n++
			}
		}
		if c.shouldWriteTransactions {
			n += uint64(len(txs.Txs))
		}
		c.discarded.Add(n)
		return
	}
	// Which peer announced which total difficulty is an observation, so it rides on
	// the event. The value itself is a property of the block, so it also goes to its
	// own forever-kept table -- the events expire at 14 days, and reading the block's
	// total difficulty out of a rollup that expires is what made it read 0 for every
	// block older than that.
	if c.recordsBlockEvents() && peer != nil {
		c.blockEvt.add(chBlockEvent{
			blockNumber: block.NumberU64(),
			blockHash:   block.Hash().Hex(),
			nodeID:      peer.ID().String(),
			source:      srcNewBlock,
			seenAt:      tfs,
			// Copied like the blockTD row below: rows sit in the batcher up to a
			// second, and this pointer is raw.TD, also held in the block cache for
			// ~10 minutes and handed to BroadcastBlock. Nothing mutates it today; it
			// was the one alias left in an otherwise uniform copy discipline.
			totalDifficulty: copyBig(td),
		})
	}
	// Only ever written from here, and never as 0: an absent row is how "no peer
	// announced it to us" is expressed, so writing 0 would recreate the sentinel
	// this table exists to remove.
	//
	// Gated on shouldWriteBlocks like every other fact row. Ungated, this was the
	// one write that happened with every flag off -- forever-kept rows with no
	// blocks row to join to, invisible to v_blocks yet accumulating permanently.
	// The value is copied because rows sit in the batcher for up to a second and
	// td aliases the caller's big.Int.
	if c.shouldWriteBlocks && td != nil && td.Sign() > 0 {
		c.blockTD.add(chBlockTD{
			hash:            block.Hash().Hex(),
			totalDifficulty: copyBig(td),
		})
	}
	if c.shouldWriteBlocks {
		c.addBlock(block.Header())
		c.writeBlockBody(block.Hash(), txs.Hashes, block.Uncles(), tfs)
	}
	if c.shouldWriteTransactions {
		c.writeTxs(txs.Txs, tfs)
	}
}

func (c *ClickHouse) WriteBlockHeaders(ctx context.Context, headers []*types.Header, tfs time.Time, isParent bool) {
	// The header row and the header event are separate concerns, gated separately.
	// Returning early on !shouldWriteBlocks made header and header_backfill the only
	// two provenance sources that also required --write-blocks, so a fleet with it
	// off recorded new_block, body, hash_announce and full_tx but silently dropped
	// header timing and the backfill marker -- and headers are still requested in
	// that configuration, so the events were produced and thrown away.
	if !c.shouldWriteBlocks && !c.recordsBlockEvents() {
		return
	}
	if c.conn == nil {
		// A blocks row and an event per header, as enabled.
		var perHeader uint64
		if c.shouldWriteBlocks {
			perHeader++
		}
		if c.recordsBlockEvents() {
			perHeader++
		}
		c.discarded.Add(perHeader * uint64(len(headers)))
		return
	}
	source := srcHeader
	if isParent {
		source = srcHeaderBackfill
	}
	for _, h := range headers {
		// A header row is complete on its own: the fields it cannot carry (tx/uncle
		// counts) live in block_bodies, so this path can never overwrite them.
		if c.shouldWriteBlocks {
			c.addBlock(h)
		}
		if c.recordsBlockEvents() {
			c.blockEvt.add(chBlockEvent{
				blockNumber:     h.Number.Uint64(),
				blockHash:       h.Hash().Hex(),
				source:          source,
				seenAt:          tfs,
				totalDifficulty: big.NewInt(0),
			})
		}
	}
}

// WriteBlockBodyArrival records the body event. Like the header sources it
// carries no peer -- the sensor requested the body -- so it is excluded from the
// propagation rollup, but it makes "which sensor got the body, and when"
// answerable. It is written on arrival, whether or not the body later checks
// out against its header, because the arrival is an observation either way.
func (c *ClickHouse) WriteBlockBodyArrival(ctx context.Context, ann BlockAnnouncement, tfs time.Time) {
	if !c.recordsBlockEvents() {
		return
	}
	if c.conn == nil {
		c.discarded.Add(1)
		return
	}
	c.blockEvt.add(chBlockEvent{
		blockNumber:     ann.Number,
		blockHash:       ann.Hash.Hex(),
		source:          srcBody,
		seenAt:          tfs,
		totalDifficulty: big.NewInt(0),
	})
}

func (c *ClickHouse) WriteBlockBody(ctx context.Context, body *eth.BlockBody, txs *bortx.Body, ann BlockAnnouncement, tfs time.Time) {
	if c.conn == nil {
		// block_bodies (skipped below when the uncles do not decode) plus one
		// block_txs row per transaction, and one transactions row per transaction
		// that is not a Bor state-sync one, counting only the tables this sensor
		// writes.
		var n uint64
		if c.shouldWriteBlocks {
			n += uint64(len(txs.Hashes))
			if _, err := body.Uncles.Items(); err == nil {
				n++
			}
		}
		if c.shouldWriteTransactions {
			n += uint64(len(txs.Txs))
		}
		c.discarded.Add(n)
		return
	}
	hash := ann.Hash

	// Each fact is skipped exactly when ITS inputs are undecodable, no wider.
	// block_bodies carries uncle facts, so a failed uncle decode skips only that
	// row -- writing it with uncle_count = 0 against the NewBlock path's real value
	// made the merge survivor arbitrary (the size_bytes defect), but the
	// transaction facts are pure functions of the transactions, which decoded
	// fine, and the first version of this fix threw those away too. Unreachable
	// either way on Bor, which produces no uncles.
	uncles, uncleErr := body.Uncles.Items()
	if uncleErr != nil {
		log.Error().Err(uncleErr).Str("hash", hash.Hex()).Msg("Failed to decode uncles from block body")
	}
	if c.shouldWriteBlocks {
		if uncleErr == nil {
			c.writeBlockBody(hash, txs.Hashes, uncles, tfs)
		} else {
			c.writeBlockTxs(hash, txs.Hashes, tfs)
		}
	}
	if c.shouldWriteTransactions {
		c.writeTxs(txs.Txs, tfs)
	}
}

func (c *ClickHouse) WriteBlockEvents(ctx context.Context, peer *enode.Node, anns []BlockAnnouncement, tfs time.Time) {
	if peer == nil {
		return
	}
	if c.conn == nil {
		c.discarded.Add(uint64(len(anns)))
		return
	}
	nodeID := peer.ID().String()
	for _, ann := range anns {
		c.blockEvt.add(chBlockEvent{
			blockNumber:     ann.Number,
			blockHash:       ann.Hash.Hex(),
			nodeID:          nodeID,
			source:          srcHashAnnounce,
			seenAt:          tfs,
			totalDifficulty: big.NewInt(0),
		})
	}
}

// WriteBlockHashFirstSeen is a no-op: earliest first-seen is derived from
// block_events by the block_events_first materialized view.
func (c *ClickHouse) WriteBlockHashFirstSeen(ctx context.Context, peer *enode.Node, hash common.Hash, tfsh time.Time) {
}

func (c *ClickHouse) WriteTransactionEvents(ctx context.Context, peer *enode.Node, hashes []common.Hash, tfs time.Time) {
	if peer == nil {
		return
	}
	if c.conn == nil {
		c.discarded.Add(uint64(len(hashes)))
		return
	}
	nodeID := peer.ID().String()
	for _, hash := range hashes {
		c.txEvt.add(chTxEvent{
			txHash: hash.Hex(),
			nodeID: nodeID,
			source: srcHashAnnounce,
			seenAt: tfs,
		})
	}
}

func (c *ClickHouse) WriteTransactions(ctx context.Context, peer *enode.Node, txs []*types.Transaction, tfs time.Time) {
	if c.conn == nil {
		// A full_tx event and a transactions row per transaction, as enabled.
		var n uint64
		if c.recordsTxEvents() && peer != nil {
			n += uint64(len(txs))
		}
		if c.shouldWriteTransactions {
			n += uint64(len(txs))
		}
		c.discarded.Add(n)
		return
	}
	// A delivered body is a distinct event from a hash announcement, and worth
	// recording under either flag: measured at ~2 rows per transaction per sensor,
	// since the sensor's LRU filters repeats, so it is not a per-peer stream.
	if c.recordsTxEvents() && peer != nil {
		nodeID := peer.ID().String()
		for _, tx := range txs {
			c.txEvt.add(chTxEvent{
				txHash: tx.Hash().Hex(),
				nodeID: nodeID,
				source: srcFullTx,
				seenAt: tfs,
			})
		}
	}
	if !c.shouldWriteTransactions {
		return
	}
	c.writeTxs(txs, tfs)
}

func (c *ClickHouse) WritePeers(ctx context.Context, peers []*p2p.Peer, tls time.Time) {
	if !c.shouldWritePeers {
		return
	}
	if c.conn == nil {
		c.discarded.Add(uint64(len(peers)))
		return
	}
	// node_id matches what the event streams record, so peers and events are
	// joinable. The enode URL is a column, not the key.
	for _, peer := range peers {
		c.peers.add(chPeerSnapshot{
			nodeID: peer.ID().String(),
			name:   peer.Fullname(),
			url:    peer.Node().URLv4(),
			caps:   peer.Info().Caps,
			seenAt: tls,
		})
	}
}

// WritePeerMessages enqueues one row per message type in the window. A window
// with no traffic writes nothing; peer_sessions records when a peer was
// connected, so silence is a session with no message rows.
func (c *ClickHouse) WritePeerMessages(ctx context.Context, peer *enode.Node, window PeerMessageWindow) {
	if !c.shouldWritePeerMessages {
		return
	}
	if c.conn == nil {
		c.discarded.Add(uint64(len(window.Counts)))
		return
	}
	nodeID := peer.ID().String()
	for key, counts := range window.Counts {
		c.peerMsgs.add(chPeerMessages{
			nodeID: nodeID,
			start:  window.Start,
			end:    window.End,
			key:    key,
			counts: counts,
		})
	}
}

// WritePeerSession enqueues an ended peer session.
func (c *ClickHouse) WritePeerSession(ctx context.Context, session PeerSession) {
	if !c.shouldWritePeerSessions {
		return
	}
	if c.conn == nil {
		c.discarded.Add(1)
		return
	}
	c.sessions.add(session)
}

// WriteSensor enqueues a row with the sensor's own identity. Every call writes
// one, so a row lost to an outage is replaced by the next peer snapshot or the
// shutdown write.
func (c *ClickHouse) WriteSensor(ctx context.Context, sensor SensorInfo) {
	if !c.shouldWriteSensor {
		return
	}
	if c.conn == nil {
		c.discarded.Add(1)
		return
	}
	c.sensor.add(sensor)
}

// startUnavailableWarning re-logs while the sensor has no connection at all, so the
// failure keeps showing up in logs and alerting instead of scrolling past once at
// startup. It does not reconnect, and now only runs for DSN/config failures -- an
// unreachable backend keeps its connection and retries per flush instead.
func (c *ClickHouse) startUnavailableWarning(ctx context.Context) {
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		ticker := time.NewTicker(chUnavailableWarnInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				log.Error().
					Uint64("rows_discarded", c.discarded.Load()).
					Msg("ClickHouse is unavailable; every write is being discarded")
			}
		}
	}()
}

// HasBlock reports whether the block is already stored, which the sensor uses to
// decide whether to backfill a parent.
//
// When the lookup cannot be answered -- no connection, or a query that fails or
// exceeds chHasBlockTimeout -- it returns true, "we have it", to suppress backfill
// rather than let every block queue parent requests that can never be satisfied.
// That is the safer degradation, but it does mean a dead backend is quiet in this
// path specifically; the per-flush insert errors are what make it visible.
//
// The deadline matters because this runs inline in the per-peer message loop on a
// context with no deadline of its own: an unreachable backend would otherwise block
// that peer for the driver's dial timeout on every single block.
// addBlock enqueues a header row and records its hash as pending for HasBlock.
func (c *ClickHouse) addBlock(h *types.Header) {
	c.blocks.add(newChBlock(h))
	c.pendingBlocks.Add(h.Hash(), struct{}{})
}

func (c *ClickHouse) HasBlock(ctx context.Context, hash common.Hash) bool {
	if c.conn == nil || c.pendingBlocks.Contains(hash) {
		return true
	}

	queryCtx, cancel := context.WithTimeout(ctx, chHasBlockTimeout)
	defer cancel()

	var exists uint8
	if err := c.conn.QueryRow(queryCtx, "SELECT 1 FROM blocks WHERE hash = ? LIMIT 1", hash.Hex()).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false
		}
		log.Debug().Err(err).Msg("Could not check whether block is stored; assuming it is to suppress backfill")
		return true
	}
	return exists == 1
}

// ClickHouseNodeList returns the URLs of the most recently seen peers in the
// sensor database at dsn. Unlike NewClickHouse, which discards everything when
// it cannot connect so the sensor keeps running, it fails, so an unreachable
// database is not mistaken for an empty node list.
func ClickHouseNodeList(ctx context.Context, dsn string, limit int) ([]string, error) {
	conn, err := openClickHouse(dsn)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := conn.Close(); err != nil {
			log.Error().Err(err).Msg("Failed to close ClickHouse connection")
		}
	}()
	if err := conn.Ping(ctx); err != nil {
		return nil, fmt.Errorf("ping ClickHouse: %w", err)
	}
	return (&ClickHouse{conn: conn}).NodeList(ctx, limit)
}

// NodeList returns the most recently seen peers' enode URLs, from the narrow
// peers_current rollup rather than grouping over the event firehose.
func (c *ClickHouse) NodeList(ctx context.Context, limit int) ([]string, error) {
	if c.conn == nil {
		return []string{}, nil
	}
	rows, err := c.conn.Query(ctx,
		"SELECT url FROM peers_current FINAL WHERE url != '' ORDER BY last_seen DESC LIMIT ?", limit)
	if err != nil {
		return nil, fmt.Errorf("query node list: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Error().Err(err).Msg("Failed to close ClickHouse rows")
		}
	}()

	// A node list is returned whole or not at all, so a row that cannot be read
	// fails the call rather than silently shortening the list.
	nodelist := []string{}
	for rows.Next() {
		var url string
		if err := rows.Scan(&url); err != nil {
			return nil, fmt.Errorf("scan node list url: %w", err)
		}
		nodelist = append(nodelist, url)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate node list: %w", err)
	}
	return nodelist, nil
}

func (c *ClickHouse) MaxConcurrentWrites() int           { return c.maxConcurrency }
func (c *ClickHouse) ShouldWriteBlocks() bool            { return c.shouldWriteBlocks }
func (c *ClickHouse) ShouldWriteBlockEvents() bool       { return c.shouldWriteBlockEvents }
func (c *ClickHouse) ShouldWriteFirstBlockEvent() bool   { return c.shouldWriteFirstBlockEvent }
func (c *ClickHouse) ShouldWriteTransactions() bool      { return c.shouldWriteTransactions }
func (c *ClickHouse) ShouldWriteTransactionEvents() bool { return c.shouldWriteTransactionEvents }
func (c *ClickHouse) ShouldWriteFirstTransactionEvent() bool {
	return c.shouldWriteFirstTransactionEvent
}
func (c *ClickHouse) ShouldWritePeers() bool        { return c.shouldWritePeers }
func (c *ClickHouse) ShouldWritePeerMessages() bool { return c.shouldWritePeerMessages }
func (c *ClickHouse) ShouldWritePeerSessions() bool { return c.shouldWritePeerSessions }
func (c *ClickHouse) ShouldWriteSensor() bool       { return c.shouldWriteSensor }

// --- helpers ---------------------------------------------------------------

// copyBig returns a defensive copy, or nil for nil. big.Int carries an internal
// slice, so Set is the copy that matters, not the struct assignment.
func copyBig(v *big.Int) *big.Int {
	if v == nil {
		return nil
	}
	return new(big.Int).Set(v)
}

// addressHex renders an address as lowercase 0x hex.
//
// NOT common.Address.Hex(), which applies the EIP-55 checksum and so returns mixed
// case. That is a display format -- it exists so a human can spot a mistyped
// address -- and these come from ecrecover and RLP, never from typing. Stored mixed
// case, an address column silently fails to join: ClickHouse string comparison is
// case-sensitive, and the Polygon staking API, block-latency and data-analysis all
// key validators on lowercase. Measured against the live validator set, 0 of 3
// real-chain signers matched as stored and all 3 matched lowercased -- a join that
// returns no rows and no error, so "no blocks had a known signer" reads as an
// answer rather than a bug.
//
// Hashes need no equivalent: common.Hash.Hex() is already lowercase, having no
// checksum to apply.
func addressHex(a common.Address) string {
	return strings.ToLower(a.Hex())
}

// newChBlock maps a header to a blocks-table row. Takes nothing but the header, so
// everything it writes is a pure function of it -- which is what makes duplicate
// rows for a hash byte-identical.
//
// mix_digest and nonce are all-zero on Bor but stored anyway: clique's
// encodeSigHeader includes them unconditionally, so a consumer re-running ecrecover
// needs them, as it needs base_fee. The post-Shanghai/Cancun header fields are
// deliberately not stored -- clique panics if any of them is non-nil, so they can
// never take part in the seal hash.
func newChBlock(h *types.Header) chBlock {
	baseFee := new(big.Int)
	if h.BaseFee != nil {
		baseFee.Set(h.BaseFee)
	}
	// Recover the block signer from the header seal so signer-based analytics
	// don't have to ecrecover on every query. Left empty when it can't be recovered.
	var signer string
	if sig, err := util.Ecrecover(h); err == nil {
		signer = addressHex(common.BytesToAddress(sig))
	}
	return chBlock{
		number:      h.Number.Uint64(),
		hash:        h.Hash().Hex(),
		parentHash:  h.ParentHash.Hex(),
		blockTime:   time.Unix(int64(h.Time), 0).UTC(),
		signer:      signer,
		coinbase:    addressHex(h.Coinbase),
		difficulty:  h.Difficulty.Uint64(),
		gasUsed:     h.GasUsed,
		gasLimit:    h.GasLimit,
		baseFee:     baseFee,
		uncleHash:   h.UncleHash.Hex(),
		stateRoot:   h.Root.Hex(),
		txRoot:      h.TxHash.Hex(),
		receiptRoot: h.ReceiptHash.Hex(),
		logsBloom:   h.Bloom.Bytes(),
		extraData:   bytes.Clone(h.Extra), // aliased peer memory; rows outlive the call
		mixDigest:   h.MixDigest.Hex(),
		nonce:       h.Nonce.Uint64(),
	}
}

// writeBlockBody records the body facts and the ordered block -> tx mapping.
//
// Deliberately stores no encoded block size: it is only knowable from a full
// NewBlock, not from a body delivered on its own, so it is not a function of the
// hash and two sensors could write differing rows for one block.
// writeBlockBody records the body facts. txHashes holds every transaction in body
// order, Bor state-sync transactions included, so tx_count and every block_txs
// tx_index match the chain.
func (c *ClickHouse) writeBlockBody(hash common.Hash, txHashes []common.Hash, uncles []*types.Header, tfs time.Time) {
	uncleHashes := make([]string, 0, len(uncles))
	for _, u := range uncles {
		uncleHashes = append(uncleHashes, u.Hash().Hex())
	}
	c.blockBodies.add(chBlockBody{
		hash:       hash.Hex(),
		txCount:    uint32(len(txHashes)),
		uncleCount: uint16(len(uncles)),
		uncles:     uncleHashes,
	})
	c.writeBlockTxs(hash, txHashes, tfs)
}

// writeBlockTxs records the ordered block -> transaction mapping alone, for the
// case where the body facts row cannot be written (undecodable uncles) but the
// transactions decoded fine.
func (c *ClickHouse) writeBlockTxs(hash common.Hash, txHashes []common.Hash, tfs time.Time) {
	blockHash := hash.Hex()
	seenDate := tfs.UTC().Truncate(24 * time.Hour)
	for i, txHash := range txHashes {
		c.blockTxs.add(chBlockTx{
			blockHash: blockHash,
			txIndex:   uint32(i),
			txHash:    txHash.Hex(),
			seenDate:  seenDate,
		})
	}
}

func (c *ClickHouse) writeTxs(txs []*types.Transaction, tfs time.Time) {
	seenDate := tfs.UTC().Truncate(24 * time.Hour)
	for _, tx := range txs {
		var from, to string
		chainID := tx.ChainId()
		if chainID == nil || chainID.Sign() <= 0 {
			chainID = c.chainID
		}
		if addr, err := types.Sender(types.LatestSignerForChainID(chainID), tx); err == nil {
			from = addressHex(addr)
		}
		if tx.To() != nil {
			to = addressHex(*tx.To())
		}
		// Selector and size but not the calldata: enough for contract-interaction
		// analysis at negligible cost.
		var selector string
		data := tx.Data()
		if len(data) >= 4 {
			selector = "0x" + hex.EncodeToString(data[:4])
		}
		txChainID := uint64(0)
		if id := tx.ChainId(); id != nil && id.IsUint64() {
			txChainID = id.Uint64()
		}
		c.txs.add(chTx{
			hash:           tx.Hash().Hex(),
			from:           from,
			to:             to,
			value:          new(big.Int).Set(tx.Value()),
			gas:            tx.Gas(),
			gasPrice:       new(big.Int).Set(tx.GasPrice()),
			gasFeeCap:      new(big.Int).Set(tx.GasFeeCap()),
			gasTipCap:      new(big.Int).Set(tx.GasTipCap()),
			nonce:          tx.Nonce(),
			txType:         tx.Type(),
			chainID:        txChainID,
			inputSelector:  selector,
			inputSize:      uint32(len(data)),
			accessListSize: uint16(len(tx.AccessList())),
			blobCount:      uint8(len(tx.BlobHashes())),
			authListSize:   uint8(len(tx.SetCodeAuthorizations())),
			seenDate:       seenDate,
		})
	}
}

// --- batching --------------------------------------------------------------

// rowBatcher buffers rows and flushes them in bulk when the buffer reaches
// maxRows or every interval. add is non-blocking: rows are dropped and
// counted when the fixed-size buffer is full, so a slow database never stalls
// the sensor hot path.
type rowBatcher[T any] struct {
	name     string
	in       chan T
	maxRows  int
	interval time.Duration
	flush    func([]T) error
	dropped  atomic.Uint64
}

func newRowBatcher[T any](ctx context.Context, wg *sync.WaitGroup, name string, maxRows int, interval time.Duration, flush func([]T) error) *rowBatcher[T] {
	b := &rowBatcher[T]{
		name:     name,
		in:       make(chan T, maxRows*2),
		maxRows:  maxRows,
		interval: interval,
		flush:    flush,
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		b.loop(ctx)
	}()
	return b
}

func (b *rowBatcher[T]) add(v T) {
	select {
	case b.in <- v:
	default:
		b.dropped.Add(1)
	}
}

func (b *rowBatcher[T]) loop(ctx context.Context) {
	ticker := time.NewTicker(b.interval)
	defer ticker.Stop()

	buf := make([]T, 0, b.maxRows)
	doFlush := func() {
		if len(buf) == 0 {
			return
		}
		if err := b.flush(buf); err != nil {
			log.Error().Err(err).Str("table", b.name).Int("rows", len(buf)).Msg("ClickHouse batch insert failed")
		}
		buf = buf[:0]
	}

	for {
		select {
		case <-ctx.Done():
			// Drain any buffered rows before exiting.
			for {
				select {
				case v := <-b.in:
					buf = append(buf, v)
					if len(buf) >= b.maxRows {
						doFlush()
					}
				default:
					doFlush()
					return
				}
			}
		case v := <-b.in:
			buf = append(buf, v)
			if len(buf) >= b.maxRows {
				doFlush()
			}
		case <-ticker.C:
			doFlush()
			if d := b.dropped.Swap(0); d > 0 {
				log.Warn().Uint64("dropped", d).Str("table", b.name).Msg("ClickHouse batcher dropped rows (buffer full)")
			}
		}
	}
}
