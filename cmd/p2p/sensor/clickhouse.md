# Sensor ClickHouse data model

The tables the `--database=clickhouse` backend writes, and how a devp2p message
becomes rows in them. The writer is `p2p/database/clickhouse.go`; the handlers that
drive it are in `p2p/protocol.go`.

The DDL itself is not in this repo — it lives in
[sensor-network-tools `clickhouse/schema.sql`](https://github.com/0xPolygon/sensor-network-tools/blob/main/clickhouse/schema.sql)
(canonical) and is mirrored into `polygon-infrastructure`, which applies it to the
ClickHouse VM.

Block numbers collide across networks, so **each network gets its own database**
(`mainnet`, `amoy`) and there is no chain column. The DSN selects it:
`--clickhouse-dsn clickhouse://user:pass@host:9000/mainnet`.

## Schema

### The split

Every kind of data is one of two things.

**Fact tables** are keyed by a hash, and every column is a pure function of that
hash. Two sensors that see the same block therefore produce byte-identical rows,
so deduplication is a storage optimisation rather than a correctness requirement
and readers never need `FINAL`.

**Observation tables** are append-only event streams — one row per (thing,
sensor, peer, time). Everything situational lives here and nowhere else: which
sensor, which peer, when, how the block was learned, and the announced total
difficulty.

The consequence worth internalising: a partially-known block cannot corrupt a
fully-known one. A header carries no transaction count, so instead of writing
`tx_count = 0` onto the block row, body facts live in their own hash-keyed table
that the header path never touches.

```mermaid
erDiagram
    blocks {
        UInt64 number PK
        String hash PK
        String parent_hash FK "-> blocks.hash, the parent block"
        DateTime block_time "header consensus timestamp"
        LowCardinality signer "precomputed ecrecover"
        LowCardinality coinbase
        UInt64 difficulty
        UInt64 gas_used
        UInt64 gas_limit
        UInt256 base_fee
        String uncle_hash
        String state_root
        String tx_root
        String receipt_root
        String logs_bloom "RAW BYTES not hex"
        String extra_data "RAW BYTES not hex"
        String mix_digest
        UInt64 nonce
    }

    block_bodies {
        String hash PK "keyed by hash alone"
        UInt32 tx_count
        UInt16 uncle_count
        Array uncles
    }

    block_txs {
        String block_hash PK
        UInt32 tx_index PK
        String tx_hash FK
        Date seen_date "version column; no TTL, kept forever"
    }

    transactions {
        String hash PK
        String from_address
        String to_address "empty for contract creation"
        UInt256 value
        UInt64 gas
        UInt256 gas_price
        UInt256 gas_fee_cap
        UInt256 gas_tip_cap
        UInt64 nonce
        UInt8 tx_type
        UInt64 chain_id
        String input_selector "first 4 bytes, no calldata"
        UInt32 input_size
        UInt16 access_list_size
        UInt8 blob_count
        UInt8 auth_list_size
        Date seen_date "version column, TTL clock"
    }

    block_events {
        UInt64 block_number PK "denormalised, leads sort key"
        String block_hash PK
        LowCardinality sensor_id PK
        LowCardinality node_id FK "devp2p node id"
        LowCardinality source "hash_announce new_block header header_backfill body"
        DateTime64 seen_at PK "ms precision"
        UInt256 total_difficulty "announced value, 0 otherwise"
    }

    tx_events {
        String tx_hash PK
        LowCardinality sensor_id
        LowCardinality node_id FK
        LowCardinality source "hash_announce full_tx"
        DateTime64 seen_at PK
    }

    peers {
        LowCardinality sensor_id PK
        String node_id PK
        String name "client version"
        String url "enode URL"
        Array caps
        DateTime64 seen_at PK
    }

    peer_messages {
        LowCardinality sensor_id PK
        String node_id PK
        DateTime64 window_start PK
        DateTime64 window_end
        LowCardinality direction PK "received sent"
        LowCardinality msg PK "eth message name"
        UInt64 messages "items, e.g. hashes"
        UInt64 packets "wire messages"
        UInt64 bytes "payload bytes"
    }

    peer_sessions {
        LowCardinality sensor_id PK
        String node_id PK
        String name "client version"
        String url "enode URL"
        Bool inbound
        UInt8 eth_version
        DateTime64 connected_at PK
        DateTime64 disconnected_at
        LowCardinality initiator "sensor peer network"
        String reason
    }

    sensors {
        LowCardinality sensor_id PK
        String node_id PK "the sensor's own"
        String url "its enode URL"
        LowCardinality version "polycli version"
        UInt64 network_id
        DateTime64 started_at
        DateTime64 seen_at "version column"
    }

    blocks         ||--o| block_bodies : "hash (when a body is seen)"
    blocks         ||--o{ block_txs : "block_hash"
    block_txs      }o--|| transactions : "tx_hash"
    blocks         ||--o{ block_events : "number + hash"
    transactions   ||--o{ tx_events : "hash"
    peers ||--o{ block_events : "node_id"
    peers ||--o{ tx_events : "node_id"
    peer_sessions ||--o{ peer_messages : "node_id + time"
    sensors ||--o{ peers : "node_id (sensors peering with each other)"
```

`blocks.parent_hash` points at another `blocks.hash`, forming the chain that reorg
and fork analysis walks. It is annotated on the column rather than drawn as a
relationship, because a self-reference renders as an easily-missed loop (or nothing
at all) depending on the mermaid version.

| Table                    | Engine                                 | Sort key                                             | Retention |
| ------------------------ | -------------------------------------- | ---------------------------------------------------- | --------- |
| `blocks`                 | `ReplacingMergeTree` (no version)      | `(number, hash)`                                     | forever   |
| `block_bodies`           | `ReplacingMergeTree`                   | `(hash)`                                             | forever   |
| `block_txs`              | `ReplacingMergeTree(seen_date)`        | `(block_hash, tx_index)`                             | forever   |
| `transactions`           | `ReplacingMergeTree(seen_date)`        | `(hash)`                                             | 14d       |
| `block_events`           | `MergeTree`                            | `(block_number, block_hash, sensor_id, seen_at)`     | 14d       |
| `tx_events`              | `MergeTree`                            | `(tx_hash, seen_at)`                                 | 14d       |
| `peers`                  | `MergeTree`                            | `(sensor_id, node_id, seen_at)`                      | 14d       |
| `peer_messages`          | `MergeTree`                            | `(sensor_id, node_id, window_start, direction, msg)` | 14d       |
| `peer_sessions`          | `MergeTree`                            | `(sensor_id, node_id, connected_at)`                 | 14d       |
| `sensors`                | `ReplacingMergeTree(seen_at)`          | `(sensor_id, node_id)`                               | forever   |
| `block_total_difficulty` | `ReplacingMergeTree(total_difficulty)` | `(hash)`                                             | forever   |
| `block_events_first`     | `AggregatingMergeTree`                 | `(block_number, block_hash, sensor_id, source)`      | 14d       |
| `tx_events_first`        | `AggregatingMergeTree`                 | `(tx_hash)`                                          | 14d       |
| `block_forks`            | `AggregatingMergeTree`                 | `(number)`                                           | forever   |
| `peers_current`          | `ReplacingMergeTree(last_seen)`        | `(sensor_id, node_id)`                               | 14d       |
| `reorg_detections`       | `MergeTree`                            | `(start_block, depth, detected_at)`                  | forever   |
| `block_latency_metrics`  | `MergeTree`                            | `(scope, hours_analyzed, timestamp)`                 | forever   |

**Retention is 14 days or forever, never anything in between.** Observations and
anything derived from them expire at 14 days; the content-addressed facts, the
analysis-job tables and `sensors` are kept. So the growth question is only about
the `forever` group — `block_txs` dominates it at roughly 47 GiB/year on mainnet
(36.9 B/row on disk after merge, ~91 transactions per block).

Things the diagram cannot carry:

- **`blocks` has no version column.** All rows for a hash are identical, so there
  is nothing to order them by. `block_time` is header-derived, which means a hash's
  duplicates always land in the same partition and the dedup key can actually
  collapse — a dedup key that spans partitions never merges.
- **No encoded block size is stored.** It is only knowable from a full `NewBlock`,
  not from a body delivered on its own, so it is not a function of the hash. Storing
  it let two sensors write differing rows for one block, and the engine picked
  arbitrarily — measured, the `0` won and the real size was discarded.
- **`block_bodies` and `block_txs` are keyed by hash alone, with no `number`.** A
  body can arrive before, or without, its header (the sensor requests the two
  separately and they race), so the height is not reliably known on that path.
  Carrying `number` would mean writing `0` when unknown, reintroducing the exact
  partial-row problem the split removes. The height is one join away.
- **`peers` → events is a join on `node_id`, not a foreign key.** It
  works only because both sides record the devp2p node id. Get this wrong and the
  join silently returns nothing.
- **`logs_bloom` and `extra_data` are raw bytes in a `String` column, not hex.**
  Readers that re-run ecrecover depend on it; hex-decoding `extra_data` corrupts it
  and silently breaks every signer-derived metric.
- **The post-Shanghai/Cancun header fields are deliberately absent.** `mix_digest`
  and `nonce` are all-zero on Bor but stored, because clique's `encodeSigHeader`
  includes them unconditionally and ecrecover needs them (as it needs `base_fee`).
  `withdrawals_root`, `blob_gas_used`, `excess_blob_gas` and `parent_beacon_root` are
  not stored: clique _panics_ if any is non-nil, so they can never take part in the
  seal hash, and they are absent from mainnet and amoy headers. Add one back with
  `ALTER TABLE ADD COLUMN` if that ever changes.
- **A fact table's partition key must be a function of its dedup key**, because
  `ReplacingMergeTree` merges only within a partition. `blocks` satisfies this via
  header-derived `block_time`. `transactions` and `block_txs` originally partitioned
  on `seen_date`, which is ingest-derived, and so stranded duplicates in separate
  partitions permanently: 10.07% of `transactions` rows survived a full
  `OPTIMIZE FINAL`, 115k hashes spanning partitions. A transaction has no intrinsic
  timestamp — unlike a block, whose header supplies one — so `seen_date` could not
  be made key-derived, and both tables now bucket on their own key —
  `cityHash64(hash)` for `transactions`, `cityHash64(block_hash)` for `block_txs`,
  16 buckets each.
- **`seen_date` is the version column on both tables.** It is the one column there
  that is not a function of the key, so without a version the surviving row's value
  was arbitrary. As a version it resolves to the latest sighting, which also means a
  re-announced pending transaction's 14 days restart from when it was last seen.
- **Addresses are stored lowercase** — `signer`, `coinbase`, `from_address`,
  `to_address`, via `addressHex`, never `common.Address.Hex()`, whose EIP-55
  checksum is a display format. ClickHouse compares case-sensitively and every
  validator identity in this pipeline is lowercase, so a checksummed address joins
  to nothing and raises nothing. Hashes are lowercase by construction.
- **Fact rows and provenance events are gated separately, per write path.** A
  `blocks` row needs `--write-blocks`; an event needs either block-event flag. Mixing
  them is the defect that recurred three times — `new_block`/`header`/`body` behind
  `--write-block-events` alone, then `full_tx` behind `--write-tx-events` alone, then
  `header`/`header_backfill` behind `--write-blocks` because `WriteBlockHeaders`
  returned early before reaching the event check. Live headers are requested
  regardless of `--write-blocks`, so `header` events were produced and discarded;
  `header_backfill` could not even be produced there, parent backfill itself being
  gated on `--write-blocks` in `getParentBlock`.
- **`ttl_only_drop_parts` requires a partition no coarser than the TTL.** It
  suppresses row-level expiry and drops a part only once every row in it has
  expired, so a partition spanning longer than the TTL pins expired rows. Both
  `*_first` rollups partitioned monthly against a 14-day TTL: once background
  merges combined a month's inserts into one part, a row from the 1st survived
  until the 31st's row expired — 44 days, sawtoothing with the calendar. Every
  table using the setting now partitions daily; the two that cannot
  (`peers_current`, hash-bucketed `transactions`) do not use it.
- **Dedup happens on merge, so duplicates are transient, not absent.** Correct
  partitioning makes them converge; it does not stop an unmerged part from holding
  two rows for a key. A reader that must not double-count still needs `FINAL` or
  `LIMIT 1 BY` — what it no longer needs is to compensate for inflation that never
  converges.

### Derived layer

Rollups are maintained by materialized views on insert. Every rollup column is a
`SimpleAggregateFunction`, which merges exactly and needs no `-State`/`-Merge`
combinators — readers apply the plain function under a `GROUP BY`.

The `v_*` views are the intended read surface, so latency arithmetic and fork
detection are defined once rather than in each consumer.

```mermaid
flowchart LR
    subgraph sensor["Written by the sensor"]
        BS[(block_events)]
        TS[(tx_events)]
        PS[(peers)]
        BL[(blocks)]
        BB[(block_bodies)]
        TX[(transactions)]
    end

    subgraph jobs["Written by the analysis jobs"]
        RD[(reorg_detections)]
        BLM[(block_latency_metrics)]
    end

    subgraph rollups["Rollups: AggregatingMergeTree fed by MVs"]
        BSF[("block_events_first
        per block x sensor x source - 14d")]
        TSF[("tx_events_first
        per tx, fleet-wide - 14d")]
        BF[("block_forks
        per height - forever")]
        PC[("peers_current
        per sensor x peer - 14d")]
    end

    subgraph views["Read surface"]
        VBL[v_block_latency]
        VBP[v_block_provenance]
        VB[v_blocks]
        VF[v_forks]
        VSC[v_sensor_coverage]
        VP[v_peers]
        VTP[v_tx_propagation]
        VR[v_reorgs]
    end

    BS -->|MV| BSF
    TS -->|MV| TSF
    BL -->|MV| BF
    PS -->|MV| PC

    BSF -->|"propagation sources only"| VBL
    BL --> VBL
    BSF -->|"every source"| VBP
    BSF --> VSC
    BF --> VF
    PC --> VP
    TSF --> VTP
    TX --> VTP
    BL --> VB
    BB --> VB
    BTD[(block_total_difficulty)] --> VB
    RD --> VR
```

`block_latency_metrics` is a report table, one row per job run per scope (`all` vs
`validated`). Its sort key `(scope, hours_analyzed, timestamp)` turns the job's
previous-run lookup into a reverse primary-index seek; on Datastore the same read
had to over-fetch 1000 rows and linearly scan for the matching pair.

Every `v_*` view distinguishes "not seen" from a zero value with a `has_*` flag
and `NULL`s: `v_blocks.has_body` (so `tx_count`/`uncle_count` are `Nullable`, and
`uncles` is `[]` only because arrays cannot be),
`v_blocks.have_total_difficulty`, `v_block_latency.has_header` (so `block_time`,
`signer` and `latency_ms` are `Nullable`), and `v_tx_propagation.has_tx`. Filter on
the flag rather than testing a column for 0.

Three traps in the derived layer:

- **`v_peers` is not optional convenience.** `peers_current` is a genuine upsert
  target, so unlike the fact tables its rows are _not_ identical. Joining it raw
  fans out over unmerged snapshots — measured at 3x inflation on a freshly loaded
  database (74 rows covering 27 distinct peers). `v_peers` collapses them with
  `argMax`.
- **Timestamp names carry their scope.** `sensor_first_seen` / `sensor_last_seen` are
  one sensor's earliest and latest; plain `first_seen` / `last_seen` are across every
  sensor; `first_seen_latency_ms` is how far behind the earliest sensor a given sensor
  was. `v_block_latency` exposes the first two side by side, so a per-sensor value is
  never mistaken for a fleet-wide one. `tx_events_first` keeps a plain `first_seen`
  because its grain is per transaction, which is already across sensors.
- **`v_block_latency.latency_ms` is `NULL` when the header has not been seen.** A
  hash announcement is routinely recorded before its header, and the join would
  otherwise supply `block_time = epoch` and yield a ~1.8e12 ms "latency" that
  destroys any percentile over the column. Filter on `has_header`. Note also that
  `latency_ms` is legitimately _negative_ for many Bor blocks: the header timestamp
  is the proposer's slot time, which can be ahead of actual propagation.

## Write paths

This backend is **pure append**. No `Write*` method reads a row back in order to
modify it; the only read on the path is `HasBlock`, used to decide whether to
backfill a missing parent. It checks the hashes of recently enqueued block rows
before querying, so a parent still waiting in its batch is not fetched again.

Every write enqueues onto a per-table `rowBatcher` that flushes every
`--clickhouse-flush-interval` (default 5s) or at a size threshold, trying each
batch up to 3 times in total. `add` is **non-blocking with drop-on-full**, so a
slow or unreachable database can never stall the sensor's hot path — it drops rows
and logs the count instead.

```mermaid
flowchart LR
    subgraph msgs["devp2p / timers"]
        M1[NewBlockHashes]
        M2[NewBlock]
        M3[BlockHeaders]
        M4[BlockBodies]
        M5["Transactions and
        PooledTransactions"]
        M6[NewPooledTransactionHashes]
        M7(["peer snapshot ticker
        --peer-snapshot-interval, 30s"])
    end

    subgraph handlers["p2p/protocol.go"]
        H1[handleNewBlockHashes]
        H2[handleNewBlock]
        H3[handleBlockHeaders]
        H4[handleBlockBodies]
        H5[processTransactions]
        H6[handleNewPooledTransactionHashes]
        H7[getParentBlock]
    end

    subgraph api["Database interface"]
        A1["WriteBlockEvents
        carries block heights"]
        A1b["WriteBlockHashFirstSeen
        NO-OP"]
        A2[WriteBlock]
        A3[WriteBlockHeaders]
        A4a["WriteBlockBodyArrival
        on arrival"]
        A4["WriteBlockBody
        once checked against the header"]
        A5[WriteTransactions]
        A6[WriteTransactionEvents]
        A7[WritePeers]
        A8[HasBlock]
    end

    subgraph tables["ClickHouse, via rowBatcher"]
        T1[(blocks)]
        T2[(block_bodies)]
        T3[(block_txs)]
        T4[(block_events)]
        T5[(transactions)]
        T6[(tx_events)]
        T7[(peers)]
    end

    M1 --> H1
    M2 --> H2
    M3 --> H3
    M4 --> H4
    M5 --> H5
    M6 --> H6
    M7 --> A7

    H1 --> A1
    H1 --> A1b
    H2 --> A2
    H3 --> A3
    H3 --> H7
    H3 -. "body that arrived first" .-> A4
    H4 --> A4a
    H4 --> A4
    H5 --> A5
    H6 --> A6
    H7 --> A8

    A1 -->|"source=hash_announce"| T4
    A2 --> T1
    A2 -->|"tx_count, uncles"| T2
    A2 -->|"announced value,
    never 0"| T9[block_total_difficulty]
    A2 --> T3
    A2 -->|"source=new_block
    + total_difficulty"| T4
    A2 --> T5
    A3 --> T1
    A3 -->|"source=header or
    header_backfill"| T4
    A4 --> T2
    A4 --> T3
    A4 --> T5
    A4 -->|"source=body"| T4
    A5 --> T5
    A5 -->|"source=full_tx"| T6
    A6 -->|"source=hash_announce"| T6
    A7 --> T7
    A8 -.->|"point read, bloom index"| T1
```

### Per-method detail

| Method                    | Writes                                                                                          | Notes                                                 |
| ------------------------- | ----------------------------------------------------------------------------------------------- | ----------------------------------------------------- |
| `WriteBlock`              | `blocks`, `block_bodies`, `block_total_difficulty`, `block_txs`, `block_events`, `transactions` | The only path with the whole block                    |
| `WriteBlockHeaders`       | `blocks`, `block_events`                                                                        | `isParent` picks `header_backfill`; gated separately  |
| `WriteBlockBodyArrival`   | `block_events`                                                                                  | Event `source = 'body'`, written on arrival           |
| `WriteBlockBody`          | `block_bodies`, `block_txs`, `transactions`                                                     | Only once checked against the header, see below       |
| `WriteBlockEvents`        | `block_events`                                                                                  | Takes `[]BlockAnnouncement`, so heights reach the row |
| `WriteBlockHashFirstSeen` | nothing                                                                                         | Derived instead, see below                            |
| `WriteTransactions`       | `transactions`, `tx_events`                                                                     | Event under either tx-event flag                      |
| `WriteTransactionEvents`  | `tx_events`                                                                                     |                                                       |
| `WritePeers`              | `peers`                                                                                         | Own ticker, not the 2s metrics tick                   |
| `WritePeerMessages`       | `peer_messages`                                                                                 | `--peer-messages-interval` and on disconnect          |
| `WritePeerSession`        | `peer_sessions`                                                                                 | On the p2p server's drop event                        |
| `WriteSensor`             | `sensors`                                                                                       | At startup, every peer snapshot and on shutdown       |
| `HasBlock`                | —                                                                                               | Reads `blocks` by hash, once per new header           |

**A body is written only once it has been checked against its header.** The
header commits to the body's transactions, uncles and withdrawals through
`txRoot`, `uncleHash` and `withdrawalsRoot`. If the header is
already known when a `BlockBodies` response arrives, the body is checked and
written straight away. If not, it is held (`p2p/bodygate.go`) and written when
the header arrives, with the time the body arrived, or dropped if it does not
match. Written unchecked, a body for the right hash with a transaction added or
removed would put a wrong `tx_count` and shifted `block_txs` indexes under the
real block hash, and `block_bodies` and `block_txs` keep whichever duplicate the
merge picks. The arrival event is written straight away either way, since it is
an observation of the sensor, not a fact about the block.

### Five things worth reading off this

**`WriteBlockHashFirstSeen` is a no-op.** Earliest first-seen is derived from the
event stream by the `block_events_first` materialized view, so there is nothing to
stamp on the block. The interface method stays because the JSON backend writes a
first-seen record from it.

Because that rollup is keyed by `source`, it replaces both Datastore column pairs at
once — `TimeFirstSeenHash`/`SensorFirstSeenHash` is `source = 'hash_announce'` and
`TimeFirstSeen`/`SensorFirstSeen` is `source = 'header'`. It expires at 14 days like
its source, so it is a pre-aggregation for query speed rather than a retention play;
`v_block_provenance` presents it. **Any latency read must restrict to the propagation
sources** (`hash_announce`, `new_block`), which `v_block_latency` does: the
sensor-requested sources carry no peer and their timestamps say when it chose to
fetch, not how fast the block arrived.

**`blocks` is written by two paths, and that is safe.** Both `WriteBlock` and
`WriteBlockHeaders` write a _complete_ header row — every column is a pure function
of the header — so ordering between them cannot matter. The fields a header cannot
carry (`tx_count`, `uncle_count`, `uncles`) go to `block_bodies`,
which the header path never touches.

This is the defect the schema redesign fixed. Previously the header path wrote
`tx_count = 0` onto the block row, and because the engine kept the row with the
newest version column, a header arriving _after_ the full block — routine during
parent backfill — permanently replaced the real counts with zeros. There is now a
regression test for exactly that ordering
(`TestClickHouseHeaderDoesNotClobberBody`).

**`total_difficulty` is written twice, to two different kinds of table.** _Which
peer announced which value_ is an observation, so it rides on the `block_events`
row (header and hash-announce events write `0` there). _The value itself_ is a
property of the block, so it also goes to `block_total_difficulty` — hash-keyed and
kept forever, written only by the `NewBlock` path and never as `0`.

It needs its own table rather than a `blocks` column for the same reason
`block_bodies` does: the header path does not know it and would write `0`, letting a
header clobber a real value. It used to be read out of `block_events_first`, which
worked only while that rollup outlived the raw stream; once retention was
normalised both were 14 days and `v_blocks.total_difficulty` returned `0` for every
older block — the same value that means "no peer ever announced it to us". Now
absence carries that meaning and `v_blocks` exposes it as `Nullable` (the table
column itself is a plain `UInt256`), so there is no sentinel.
`TestClickHouseTotalDifficultySurvivesEventExpiry` covers it.

**Block heights have to reach `WriteBlockEvents`.** `block_events` leads its sort
key with `block_number`, which is what lets a reader fetch a whole range in one
query instead of one point lookup per hash. `NewBlockHashes` carries the numbers, so
the interface takes `[]database.BlockAnnouncement` rather than bare hashes —
and since `p2p.NewBlockHashesPacket` is defined as a slice of exactly that type, a
decoded packet is handed to the backend with no copy or conversion.

**Peer identity is the devp2p node id**, not the enode URL, on both event
streams — so events join to `peers` / `peers_current`. The retired Datastore
backend used `peer.URLv4()` here, which is why peers and events could not be joined
on that backend.

### Peer traffic and sessions

`peer_messages` records what each peer sends and is sent, not just which blocks
and transactions it announced. Each connection counts, per message name and
direction:

- `messages`: items, as the handlers count them (hashes in an announcement,
  headers in a response, transactions in a batch).
- `packets` and `bytes`: wire messages and their payload sizes, counted where
  messages are read and written, so the status handshake and message codes the
  sensor has no handler for (`Unknown(0x0b)`) are counted too.

Counting is lock-free (atomic counters per direction and message code), so a
message counted while a window is being written can have its packet and its
bytes land in adjacent windows; nothing is lost or counted twice.

Every `--peer-messages-interval` (1m) the sensor writes each connected peer's
counts since its previous write, one row per message name and direction, and
writes the remainder when the peer disconnects. A connection's windows are
contiguous, never overlap and start on distinct milliseconds, so no two rows
describe the same traffic. Both tables are append-only `MergeTree` with
`non_replicated_deduplication_window`: a retried insert resends the identical
batch, which ClickHouse drops, so the tables can be summed without `FINAL`. A
window with no traffic writes nothing. The per-peer API counts come from the
same counters.

Only peers that complete the status exchange are recorded in either table.
Connections that fail it, mostly peers of other networks found by discovery,
write nothing.

So a silent peer has no rows, which looks the same as no peer. `peer_sessions`
tells them apart: one row per connection, written when it ends, with its
connect and disconnect times and how it ended:

- `sensor`: the sensor's handler rejected a message and returned an error.
  `reason` is that error. A failed write to the peer is not the sensor's doing.
- `peer`: the peer sent a devp2p disconnect. `reason` is its disconnect reason,
  `unknown disconnect reason N` for a code devp2p doesn't name, or
  `invalid disconnect reason` for a malformed one.
- `network`: the connection closed, timed out or failed a write without a
  disconnect message, so either side may have caused it.

The reason comes from the p2p server's drop event, which follows the eth
protocol's return, so the session is held until then. The sensor ended a session
only if the reason is its own handler's error: a handler that fails because the
peer had already gone reports the peer's reason instead.

On shutdown the sensor disconnects its peers with `client quitting` and stops the
p2p server, and keeps recording drops until every connection has finished and
every session has its drop event. The whole shutdown, including stopping the
server, shares one 5s budget before the database closes, so with a healthy
database buffered rows are flushed within a container stop's grace period; a
second interrupt cuts that 5s peer shutdown short, but not the final database
flush (see [The sensor's own identity](#the-sensors-own-identity)). Sessions the
sensor ended this way are written as ended by the sensor with reason `sensor
stopped`; a peer that leaves on its own during shutdown keeps its reason. The drop
event carries only the reason's text, so a peer that itself sends `client
quitting` during shutdown is recorded as `sensor stopped` too. Anything still
unresolved is then written before the database closes: a message the sensor
rejected keeps its error; otherwise as `sensor stopped` if it ended during
shutdown, from the protocol's own error, or `no drop event`.

Sessions open when the sensor crashes or is killed are never written; their
traffic up to the last flush is in `peer_messages`.

Sent counts are taken when the write is attempted. Both tables are off by default
(`--write-peer-messages`, `--write-peer-sessions`).

### The sensor's own identity

Sensors peer with each other, so every sensor shows up in the others' `peers`,
`peer_messages` and `peer_sessions` like any other node. A sensor that
rebroadcasts blocks or transaction hashes is also a source in the others'
`block_events` and `tx_events`, so a sensor relaying to another can set its
first-seen time; the first-seen rollups keep no `node_id` and cannot be filtered
afterwards. With `--write-sensor` (off by default) each sensor writes its own
node ID, enode URL, polycli version and network ID to `sensors` at startup, on
every `--peer-snapshot-interval` and when it shuts down, so other sensors' rows
can be filtered out by node ID:

```sql
node_id NOT IN (SELECT node_id FROM sensors)
```

Sensors of other networks connect too, but fail the status exchange, so they
only appear in `peers` snapshots taken during it, and in `peers_current` built
from them. Each network's database lists only its own sensors, so for those
tables the filter has to read every network's `sensors` table:

```sql
node_id NOT IN (SELECT node_id FROM <network_a>.sensors
                UNION ALL SELECT node_id FROM <network_b>.sensors)
```

The table is `ReplacingMergeTree(seen_at)` on `(sensor_id, node_id)`: read it with
`FINAL` for one row per identity with its latest `seen_at`, which is when that
sensor last queued a row that reached the database; rows dropped during a database
outage leave it older than the sensor's last write. It is not a history of runs: a
restart with the same key replaces the row, so `started_at` is only the latest
run's start. To list sensors, group by `sensor_id` with `argMax(..., seen_at)`: a
sensor whose key changed has a row per node ID. The `NOT IN` filters above only
need the set of node IDs, so they need no `FINAL`.

On SIGINT or SIGTERM the sensor queues a shutdown row as soon as shutdown
finishes, within the 5s shutdown budget above. It goes out in the next periodic
flush, or at the latest when the database closes; with a healthy ClickHouse that
lands within a container stop's grace period. If inserts are failing, each flush
makes up to 3 attempts, and the shutdown row can wait behind a flush that is
already retrying, so it can take about twice one flush. How long an attempt takes
depends on the failure: a refused connection fails at once; an unreachable host
fails at the dial timeout (5s per host in the DSN by default, or its
`dial_timeout`), and so does a server that accepts connections but never completes
the handshake, about 15s per flush with one host; only an already-open pooled
connection that hangs mid-insert holds an attempt for the full 30s, up to 90s per
flush. Docker's default 10s stop grace period is shorter than all but the first
case. A grace period that ends first loses the shutdown row, and a second
interrupt does not cut the final flush short: only a signal the sensor does not
handle stops it. SIGKILL, an OOM kill, a signal the sensor does not handle (such
as SIGHUP or SIGQUIT) or a panic outside the main goroutine writes no shutdown row
at all, and also loses rows still waiting in the batcher (flushed every
`--clickhouse-flush-interval`); a panic in the main goroutine after startup still
runs the shutdown. In those cases `seen_at` can be more than one
`--peer-snapshot-interval` before the sensor stopped.

A row lost to a database outage is replaced by the next snapshot. The URL
follows the address NAT discovers after startup, so the startup row can hold a
local address; read the URL with `FINAL` or `argMax(url, seen_at)`, not `any`.
The shutdown row keeps the URL from the last snapshot, since the p2p server has
stopped by then.

The table is kept forever, so a node ID that has written a row stays excluded even
if its sensor stops refreshing it (restarted with the same key but without
`--write-sensor`, or a long outage), and a sensor whose key changes stays excluded
from older data under its previous node ID. A sensor run without `--key` or
`--key-file`, or whose `--key-file` is on storage that does not survive a restart,
gets a new node ID on every run. With `--write-sensor` that is a new row per run;
without it, the new node ID is never excluded. A missing `--key-file` on
persistent storage is created with a new key, which later runs load, so the node
ID changes only once.

### Write volume

Batch sizes are per table (`chBlockBatch` and friends): 5,000 blocks, 5,000 bodies,
20,000 block-txs, 50,000 block events, 20,000 transactions, 50,000 tx events,
2,000 peers, 50,000 peer messages, 2,000 peer sessions, 100 sensor rows — and `block_total_difficulty` reuses the 5,000 of bodies, its rows
being at most one per block, the same cardinality.

`tx_events` is the volume driver, and only its `hash_announce` rows are: every peer
that announces a hash produces one, so the count scales with `--max-peers`. The
`--write-tx-events` / `--write-first-tx-event` pair is what bounds it — whether the
table receives every announcement or only first events. `full_tx` rows are recorded
under either flag, because a delivered body is roughly 2 rows per transaction per
sensor rather than a per-peer stream. Blocks work the same way, via
`recordsBlockEvents` / `recordsTxEvents`.

Peer snapshots are their own cadence. The 2s tick in `sensor.go` still drives the
Prometheus gauge and the local peer file, but persisting up to `--max-peers` rows
every 2s is a large amount of near-duplicate data to answer one question ("who is
connected now"), so the database write runs on `--peer-snapshot-interval` (30s) and
reads go through `peers_current`.
