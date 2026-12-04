# `polycli p2p sensor`

> Auto-generated documentation.

## Table of Contents

- [Description](#description)
- [Usage](#usage)
- [Flags](#flags)
- [See Also](#see-also)

## Description

Start a devp2p sensor that discovers other peers and will receive blocks and transactions.

```bash
polycli p2p sensor [nodes file] [flags]
```

## Usage

Running the sensor will do peer discovery and continue to watch for blocks and
transactions from those peers. This is useful for observing the network for
forks and reorgs without the need to run the entire full node infrastructure.

The sensor can persist data to ClickHouse or write it as JSON to stdout. If no nodes.json file exists at the specified path, it
will be created automatically.

The bootnodes may change, so refer to the [Polygon Knowledge Layer][bootnodes]
if the sensor is not discovering peers.

## Data Model

- [ClickHouse data model](/cmd/p2p/sensor/clickhouse.md) — tables and write paths

The ClickHouse backend is append-only and batched. Select it with
`--database=clickhouse` and pass `--clickhouse-dsn`. The Google Cloud Datastore
backend has been removed: `--database=datastore` now fails, so switch to
`--database=clickhouse`. `--project-id`, `--database-id` and `--ttl` only applied
to Datastore; they are deprecated and ignored. The ClickHouse DDL lives in `clickhouse/schema.sql` in the
sensor-network-tools repo, not here.

## JSON-RPC Server

The sensor runs a JSON-RPC server on port 8545 (configurable via `--rpc-port`)
that supports a subset of Ethereum JSON-RPC methods using cached data.

### Supported Methods

| Method                                  | Description                                        |
| --------------------------------------- | -------------------------------------------------- |
| `eth_chainId`                           | Returns the chain ID                               |
| `eth_blockNumber`                       | Returns the current head block number              |
| `eth_gasPrice`                          | Returns suggested gas price based on recent blocks |
| `eth_getBlockByHash`                    | Returns block by hash                              |
| `eth_getBlockByNumber`                  | Returns block by number (if cached)                |
| `eth_getTransactionByHash`              | Returns transaction by hash                        |
| `eth_getTransactionByBlockHashAndIndex` | Returns transaction at index in block              |
| `eth_getBlockTransactionCountByHash`    | Returns transaction count in block                 |
| `eth_getUncleCountByBlockHash`          | Returns uncle count in block                       |
| `eth_sendRawTransaction`                | Broadcasts signed transaction to peers             |

### Limitations

Methods requiring state or receipts are not supported:

- `eth_getBalance`, `eth_getCode`, `eth_call`, `eth_estimateGas`
- `eth_getTransactionReceipt`, `eth_getLogs`

Data is served from an LRU cache, so older blocks/transactions may not be available.

## Metrics

The sensor exposes Prometheus metrics at `http://localhost:2112/metrics`
(configurable via `--prom-port`). For a complete list of available metrics, see
[polycli_p2p_sensor_metrics.md](polycli_p2p_sensor_metrics.md).

## Rebroadcasting

The sensor can rebroadcast the transactions and blocks it receives back to its
peers via `--broadcast-txs`, `--broadcast-tx-hashes`, `--broadcast-blocks`, and
`--broadcast-block-hashes`.

When block rebroadcasting is enabled (`--broadcast-blocks` or
`--broadcast-block-hashes`), the sensor validates the block signer before
rebroadcasting by default (`--validate-block-signer`, enabled by default): it
recovers the signer from the block header and only rebroadcasts blocks signed by
an address in the current Heimdall validator set. Set
`--validate-block-signer=false` to rebroadcast every block regardless of signer.

By default (`--cache-only-validated-blocks`), blocks from unknown signers are
still recorded to the database and their headers/bodies are still requested, but
they are not kept in the in-memory serving cache — so the sensor neither
rebroadcasts them nor serves them to peers on request, and they cannot evict
legitimate blocks from the cache. Set `--cache-only-validated-blocks=false` to
cache every block while still gating rebroadcast by signer.

The validator set is fetched from `--heimdall-url` at startup (the sensor aborts
if this initial fetch fails) and refreshed on the `--validator-set-refresh`
interval.

### Transaction Validation

When transaction rebroadcasting is enabled (`--broadcast-txs` or
`--broadcast-tx-hashes`), the sensor validates each transaction before
forwarding it (`--validate-broadcast-txs`, enabled by default). Without this,
any peer can push malformed or unmineable transactions through the sensor to
every other peer it is connected to.

Validation is the stateless half of a node's transaction admission rules, the
same checks `go-ethereum` applies before a transaction enters its pool:

- signature recovery against the `--network-id` chain ID, which rejects forged
  signatures and transactions signed for another chain
- transaction type (blob transactions are never forwarded, since the sensor has
  no sidecar to forward with them)
- encoded size, capped at 128KB
- gas below the intrinsic cost, or above the head block's gas limit
- init code size for contract creations
- oversized fee fields, and a tip cap above the fee cap

Nonce and balance are deliberately not checked. The sensor holds no chain state,
and those checks would cost an RPC round trip per sender.

The head block gates the gas limit check and supplies the fork rules, and the
head is peer-supplied, so `UpdateHeadBlock` only accepts a block whose signer is
in the validator set when one is configured (`--validate-block-signer`). Without
that, a peer could declare a head with a gas limit of zero and have every honest
transaction rejected. On a chain with no validator set the head is unguarded, as
it was before.

Fork rules are assumed current: every fork through Prague is treated as active,
since neither `--network-id` nor `--fork-id` yields a fork schedule. Later forks
mostly add transaction types, but two of them tighten — Shanghai caps init code
size and Prague adds the calldata floor gas cost — so on a chain that has not
adopted those, large deployments and calldata-heavy transactions are dropped as
`init_code_too_large` or `intrinsic_gas`. Turn validation off on such a chain.

The signer is bound to `--network-id`. On the networks this targets that is also
the chain ID; on a chain where the two differ, every transaction fails sender
recovery and nothing is forwarded. The sensor logs the chain ID it validates
against at startup.

Two fee floors are configurable on top of those rules, mirroring the two bor
exposes:

| Flag                        | bor equivalent         | Effect                              |
| --------------------------- | ---------------------- | ----------------------------------- |
| `--broadcast-min-tip`       | `--txpool.pricelimit`  | Floor in wei on the tip cap         |
| `--broadcast-min-gas-price` | `--miner.gasprice`     | Floor in wei on the fee cap         |

Both default to `0`. On Polygon both of bor's are pinned at 25 gwei by PIP-35,
and a tip cap can never exceed its fee cap, so setting the tip floor alone is
usually enough.

There is deliberately **no base fee filter**. Bor applies none when it gossips a
transaction it has just accepted; the base fee only gates its periodic
re-broadcast of stuck pending transactions, which is not what the sensor is
doing when it forwards what it just received. A fractional base fee floor was
implemented here and removed: on ~100k mainnet transactions it accounted for 97%
of all rejections while every other check accounted for none, so it was doing
nearly all of the filtering while dropping transactions bor itself would have
relayed. The sensor's head also lags the chain by a median of 2 blocks and up to
7, so the comparison ran against a stale base fee.

Validation gates rebroadcasting only. Rejected transactions are still cached,
served on request, and written to the database, so the sensor keeps a complete
record of the spam it declines to amplify. Transactions submitted to the
sensor's own `eth_sendRawTransaction` endpoint bypass these checks.

Two metrics track what is being dropped: `sensor_broadcast_txs_validated`
(labeled `result="accepted"|"rejected"`) gives the drop ratio, and
`sensor_broadcast_txs_rejected` breaks the rejections down by `reason`.
Transactions that fail to decode at all never reach validation and are counted
separately by `sensor_tx_decode_errors`.

## Fork IDs

Peers exchange EIP-2124 fork IDs in the status handshake: a checksum of the
genesis hash and every fork activated so far, plus the next scheduled fork. A
hard fork changes the fork ID at its activation block, and an upgraded node
then rejects a peer that still advertises the old one with no next fork.
Connections opened before a fork survive it, since the fork ID is only checked
in the handshake, so a sensor with a fixed fork ID keeps working until it
restarts after the fork. From then on it only reaches nodes that never
upgraded.

With `--fork-id` alone the sensor advertises that fork ID with no next fork and
only accepts peers on it, so it has to be changed at every fork.

With `--fork-blocks` (and `--fork-times` for forks activated by timestamp), the
sensor derives its fork IDs from `--genesis-hash` and the forks, as a node does
from its chain config:

- It advertises the fork ID for its current head, including the next scheduled
  fork, so it moves to the new fork ID when the head passes the fork, with no
  restart or config change.
- It accepts peers on any fork ID in the schedule, including nodes that never
  upgraded past a fork.
- If `--fork-id` is also set, it must be one of the schedule's fork IDs, which
  catches a wrong genesis hash or fork list at startup.
- A peer on the sensor's own fork ID that expects a different next fork is
  logged as a warning, which catches a wrong scheduled fork before it
  activates.

List every fork that changes the fork ID, including ones scheduled but not yet
active. Forks at block 0 and repeated blocks are ignored, as nodes do. The list
is the fork blocks in the client's chain config that it includes in the fork ID;
the sensor logs the fork IDs it accepts at startup, so check them against the
fork IDs the client release publishes.

## Examples

### Mainnet

To run a Polygon Mainnet sensor, copy the `genesis.json` from [here][mainnet-genesis].

```bash
polycli p2p sensor nodes.json \
  --bootnodes "enode://b8f1cc9c5d4403703fbf377116469667d2b1823c0daf16b7250aa576bacf399e42c3930ccfcb02c5df6879565a2b8931335565f0e8d3f8e72385ecf4a4bf160a@3.36.224.80:30303,enode://8729e0c825f3d9cad382555f3e46dcff21af323e89025a0e6312df541f4a9e73abfa562d64906f5e59c51fe6f0501b3e61b07979606c56329c020ed739910759@54.194.245.5:30303" \
  --network-id 137 \
  --sensor-id "sensor" \
  --write-blocks=true \
  --write-block-events=true \
  --write-txs=true \
  --write-tx-events=true \
  --genesis-hash "0xa9c28ce2141b56c474f1dc504bee9b01eb1bd7d1a507580d5519d4437a97de1b" \
  --fork-id "22d523b2" \
  --fork-blocks "3395000,14750000,23850000,50523000,54876000,73440256,98803800" \
  --rpc "https://polygon-rpc.com" \
  --discovery-dns "enrtree://AKUEZKN7PSKVNR65FZDHECMKOJQSGPARGTPPBI7WS2VUL4EGR6XPC@pos.polygon-peers.io" \
  --pprof \
  --verbosity 700 \
  --pretty-logs=true \
  --database "json"
```

### Amoy

To run a Polygon Amoy sensor, copy the `genesis.json` from [here][amoy-genesis].

```bash
polycli p2p sensor amoy-nodes.json \
  --bootnodes "enode://b8f1cc9c5d4403703fbf377116469667d2b1823c0daf16b7250aa576bacf399e42c3930ccfcb02c5df6879565a2b8931335565f0e8d3f8e72385ecf4a4bf160a@3.36.224.80:30303,enode://8729e0c825f3d9cad382555f3e46dcff21af323e89025a0e6312df541f4a9e73abfa562d64906f5e59c51fe6f0501b3e61b07979606c56329c020ed739910759@54.194.245.5:30303" \
  --network-id 80002 \
  --sensor-id "sensor-amoy" \
  --write-blocks=true \
  --write-block-events=true \
  --write-txs=true \
  --write-tx-events=true \
  --genesis-hash "0x7202b2b53c5a0836e773e319d18922cc756dd67432f9a1f65352b61f4406c697" \
  --fork-id "dbfe071c" \
  --fork-blocks "73100,5423600,22765056,54483500" \
  --rpc "https://rpc-amoy.polygon.technology" \
  --discovery-dns "enrtree://AKUEZKN7PSKVNR65FZDHECMKOJQSGPARGTPPBI7WS2VUL4EGR6XPC@amoy.polygon-peers.io" \
  --pprof \
  --verbosity 700 \
  --pretty-logs=true \
  --database "json"
```

[mainnet-genesis]: https://github.com/0xPolygon/bor/blob/master/builder/files/genesis-mainnet-v1.json
[amoy-genesis]: https://github.com/0xPolygon/bor/blob/master/builder/files/genesis-amoy.json
[bootnodes]: https://docs.polygon.technology/pos/reference/seed-and-bootnodes/

## Flags

```bash
      --api-port uint                        port API server will listen on (default 8080)
      --blocks-cache-ttl duration            time to live for block cache entries (0 for no expiration) (default 10m0s)
  -b, --bootnodes string                     comma separated nodes used for bootstrapping
      --broadcast-block-hashes               broadcast block hashes to peers
      --broadcast-blocks                     broadcast full blocks to peers
      --broadcast-min-gas-price uint         minimum gas fee cap in wei a transaction must offer to be rebroadcast, matching bor's --miner.gasprice (0 to disable)
      --broadcast-min-tip uint               minimum gas tip cap in wei a transaction must offer to be rebroadcast, matching bor's --txpool.pricelimit (0 to disable)
      --broadcast-tx-hashes                  broadcast transaction hashes to peers
      --broadcast-txs                        broadcast full transactions to peers
      --broadcast-workers int                number of concurrent broadcast workers (default 4)
      --cache-only-validated-blocks          only cache and serve blocks signed by a known validator (unknown-signer blocks are still recorded to the database); has no effect without --validate-block-signer (default true)
      --clickhouse-dsn string                ClickHouse DSN, e.g. clickhouse://user:pass@host:9000/sensor (used with --database=clickhouse)
      --clickhouse-flush-interval duration   how often to flush partially filled ClickHouse batches; lower values make rows
                                             visible sooner but create more parts for ClickHouse to merge (default 5s)
      --database string                      which database to persist data to, options are:
                                               - clickhouse (ClickHouse, see --clickhouse-dsn)
                                               - json (output to stdout)
                                               - none (no persistence) (default "none")
      --dial-ratio int                       ratio of inbound to dialed connections (dial ratio of 2 allows 1/2 of connections to be dialed, setting to 0 defaults to 3)
      --discovery-dns string                 DNS discovery ENR tree URL
      --discovery-port int                   UDP P2P discovery port (default 30303)
      --fork-blocks uints                    comma separated activation blocks of every fork in the chain's fork ID, including scheduled ones; with --genesis-hash the sensor derives its fork ID from them (see Fork IDs) (default [])
      --fork-id bytesHex                     hex encoded fork ID (omit 0x) (default 22D523B2)
      --fork-times uints                     comma separated activation timestamps of every time-based fork after genesis, including scheduled ones (see --fork-blocks) (default [])
      --genesis-hash string                  genesis block hash (default "0xa9c28ce2141b56c474f1dc504bee9b01eb1bd7d1a507580d5519d4437a97de1b")
      --heimdall-url string                  heimdall REST URL for the validator set (used to validate blocks before rebroadcast) (default "https://heimdall-api.polygon.technology")
  -h, --help                                 help for sensor
      --key string                           hex-encoded private key (cannot be set with --key-file)
  -k, --key-file string                      private key file (cannot be set with --key)
      --known-txs-bloom-hashes uint          number of hash functions for known txs bloom filter (default 7)
      --known-txs-bloom-size uint            bloom filter size in bits for tracking known transactions per peer (default ~40KB per filter,
                                             optimized for ~32K elements with ~1% false positive rate) (default 327680)
      --max-blocks int                       maximum blocks to track across all peers (0 for no limit) (default 1024)
  -D, --max-db-concurrency int               maximum number of concurrent database operations to perform (increasing this
                                             will result in less chance of missing data but can significantly increase memory usage) (default 10000)
      --max-known-blocks int                 maximum block hashes to track per peer (0 for no limit) (default 1024)
      --max-parents int                      maximum parent block hashes to track per peer (0 for no limit) (default 1024)
  -m, --max-peers int                        maximum number of peers to connect to (default 2000)
      --max-queued-txs int                   maximum transaction announcements to queue per peer (default 4096)
      --max-requests int                     maximum request IDs to track per peer (0 for no limit) (default 2048)
      --max-tx-packet-size int               target size in bytes for transaction broadcast packets (default 102400)
      --max-txs int                          maximum transactions to cache for serving to peers (0 for no limit) (default 32768)
      --nat string                           NAT port mapping mechanism (any|none|upnp|pmp|pmp:<IP>|extip:<IP>) (default "any")
  -n, --network-id uint                      filter discovered nodes by this network ID
      --no-discovery                         disable P2P peer discovery
      --parents-cache-ttl duration           time to live for parent hash cache entries (0 for no expiration) (default 5m0s)
      --peer-messages-interval duration      how often to write per-peer message counts (requires --write-peer-messages);
                                             each write is one row per message type and direction a peer used (default 1m0s)
      --peer-snapshot-interval duration      how often to persist the connected-peer set (requires --write-peers); lower
                                             values multiply write volume by up to --max-peers rows per tick (default 30s)
      --port int                             TCP network listening port (default 30303)
      --pprof                                run pprof server
      --pprof-port uint                      port pprof runs on (default 6060)
      --prom                                 run Prometheus server (default true)
      --prom-port uint                       port Prometheus runs on (default 2112)
      --proxy-rpc                            proxy unsupported RPC methods to the --rpc endpoint
      --proxy-rpc-timeout duration           timeout for proxied RPC requests (default 30s)
      --requests-cache-ttl duration          time to live for requests cache entries (0 for no expiration) (default 5m0s)
      --rpc string                           RPC endpoint used to fetch latest block (default "https://polygon-rpc.com")
      --rpc-port uint                        port for JSON-RPC server to receive transactions (default 8545)
  -s, --sensor-id string                     sensor ID when writing block/tx events
      --static-nodes string                  static nodes file
      --trusted-nodes string                 trusted nodes file
      --tx-batch-timeout duration            timeout for batching transactions before broadcast (default 500ms)
      --tx-broadcast-queue-size int          capacity of transaction broadcast queue (default 100000)
      --txs-cache-ttl duration               time to live for transaction cache entries (0 for no expiration) (default 10m0s)
      --validate-block-signer                only rebroadcast blocks signed by a validator in the heimdall validator set (default true)
      --validate-broadcast-txs               only rebroadcast transactions that pass stateless validation (signature, chain ID, size,
                                             intrinsic gas, fees); rejected transactions are still cached and written to the database (default true)
      --validator-set-refresh duration       interval to refresh the validator set from heimdall (default 5m0s)
      --write-block-events                   write block events to database (default true)
  -B, --write-blocks                         write blocks to database (default true)
      --write-first-block-event              write one block event on first-seen only; ignored when --write-block-events is set
      --write-first-tx-event                 write one transaction event on first-seen only; ignored when --write-tx-events is set
      --write-peer-messages                  write per-peer message counts (items, packets and payload bytes per message
                                             type and direction) to the database every --peer-messages-interval and when a
                                             peer disconnects
      --write-peer-sessions                  write a row per ended peer connection with its connect and disconnect times,
                                             the disconnect reason, and whether the sensor, the peer, or the network ended it
      --write-peers                          write peers to database (default true)
      --write-sensor                         write sensor's own node ID, enode URL, version and network ID to database at
                                             startup, every --peer-snapshot-interval and on shutdown, so other sensors can
                                             tell its rows apart from peers
      --write-tx-events                      write transaction events to database (this option can significantly increase CPU and memory usage) (default true)
  -t, --write-txs                            write transactions to database (this option can significantly increase CPU and memory usage) (default true)
```

The command also inherits flags from parent commands.

```bash
      --config string      config file (default is $HOME/.polygon-cli.yaml)
      --pretty-logs        output logs in pretty format instead of JSON (default true)
  -v, --verbosity string   log level (string or int):
                             0   - silent
                             100 - panic
                             200 - fatal
                             300 - error
                             400 - warn
                             500 - info (default)
                             600 - debug
                             700 - trace (default "info")
```

## See also

- [polycli p2p](polycli_p2p.md) - Set of commands related to devp2p.
