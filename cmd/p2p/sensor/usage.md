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
