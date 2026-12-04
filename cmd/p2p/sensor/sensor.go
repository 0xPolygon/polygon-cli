package sensor

import (
	"context"
	"crypto/ecdsa"
	_ "embed"
	"errors"
	"fmt"
	"math/big"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"net/http"
	_ "net/http/pprof"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/event"
	ethp2p "github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/dnsdisc"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/p2p/nat"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"

	"github.com/0xPolygon/polygon-cli/cmd/version"
	"github.com/0xPolygon/polygon-cli/flag"
	"github.com/0xPolygon/polygon-cli/p2p"
	"github.com/0xPolygon/polygon-cli/p2p/database"
	ds "github.com/0xPolygon/polygon-cli/p2p/datastructures"
	"github.com/0xPolygon/polygon-cli/rpctypes"
)

type (
	sensorParams struct {
		Bootnodes                        string
		NetworkID                        uint64
		NodesFile                        string
		StaticNodesFile                  string
		TrustedNodesFile                 string
		ClickHouseDSN                    string
		ClickHouseFlushInterval          time.Duration
		SensorID                         string
		MaxPeers                         int
		MaxDatabaseConcurrency           int
		ShouldWriteBlocks                bool
		ShouldWriteBlockEvents           bool
		ShouldWriteFirstBlockEvent       bool
		ShouldWriteTransactions          bool
		ShouldWriteTransactionEvents     bool
		ShouldWriteFirstTransactionEvent bool
		ShouldWritePeers                 bool
		PeerSnapshotInterval             time.Duration
		ShouldWritePeerMessages          bool
		PeerMessagesInterval             time.Duration
		ShouldWritePeerSessions          bool
		ShouldWriteSensor                bool
		ShouldBroadcastTx                bool
		ShouldBroadcastTxHashes          bool
		ShouldBroadcastBlocks            bool
		ShouldBroadcastBlockHashes       bool
		BroadcastWorkers                 int
		TxBatchTimeout                   time.Duration
		TxBroadcastQueueSize             int
		MaxTxPacketSize                  int
		MaxQueuedTxs                     int
		ValidateBlockSigner              bool
		ValidateBroadcastTxs             bool
		BroadcastMinGasPrice             uint64
		BroadcastMinTip                  uint64
		CacheOnlyValidatedBlocks         bool
		HeimdallURL                      string
		ValidatorSetRefresh              time.Duration
		ShouldRunPprof                   bool
		PprofPort                        uint
		ShouldRunPrometheus              bool
		PrometheusPort                   uint
		APIPort                          uint
		RPCPort                          uint
		KeyFile                          string
		PrivateKey                       string
		Port                             int
		DiscoveryPort                    int
		RPC                              string
		GenesisHash                      string
		ForkID                           []byte
		ForkBlocks                       []uint
		ForkTimes                        []uint
		DialRatio                        int
		NAT                              string
		DiscoveryDNS                     string
		Database                         string
		NoDiscovery                      bool
		ProxyRPC                         bool
		ProxyRPCTimeout                  time.Duration
		RequestsCache                    ds.LRUOptions
		ParentsCache                     ds.LRUOptions
		BlocksCache                      ds.LRUOptions
		TxsCache                         ds.LRUOptions
		KnownTxsBloom                    ds.BloomSetOptions
		KnownBlocksMax                   int

		bootnodes    []*enode.Node
		staticNodes  []*enode.Node
		trustedNodes []*enode.Node
		privateKey   *ecdsa.PrivateKey
		forks        p2p.ForkSchedule
		nat          nat.Interface
	}
)

var (
	//go:embed usage.md
	sensorUsage       string
	inputSensorParams sensorParams

	// Bound to the deprecated Datastore flags, which are accepted and ignored.
	deprecatedProjectID, deprecatedDatabaseID string
	deprecatedTTL                             time.Duration
)

// SensorCmd represents the sensor command. This is responsible for starting a
// sensor and transmitting blocks and transactions to a database.
var SensorCmd = &cobra.Command{
	Use:   "sensor [nodes file]",
	Short: "Start a devp2p sensor that discovers other peers and will receive blocks and transactions.",
	Long:  sensorUsage,
	Args:  cobra.MinimumNArgs(1),
	PreRunE: func(cmd *cobra.Command, args []string) (err error) {
		inputSensorParams.NodesFile = args[0]
		_, err = p2p.ReadNodeSet(inputSensorParams.NodesFile)
		if err != nil {
			log.Warn().Err(err).Msgf("Creating nodes file %v because it does not exist", inputSensorParams.NodesFile)
		}

		if len(inputSensorParams.StaticNodesFile) > 0 {
			inputSensorParams.staticNodes, err = p2p.ReadNodeSet(inputSensorParams.StaticNodesFile)
			if err != nil {
				log.Warn().Err(err).Msgf("Static nodes file %v not found", inputSensorParams.StaticNodesFile)
			}
		}

		if len(inputSensorParams.TrustedNodesFile) > 0 {
			inputSensorParams.trustedNodes, err = p2p.ReadNodeSet(inputSensorParams.TrustedNodesFile)
			if err != nil {
				log.Warn().Err(err).Msgf("Trusted nodes file %v not found", inputSensorParams.TrustedNodesFile)
			}
		}

		if len(inputSensorParams.Bootnodes) > 0 {
			inputSensorParams.bootnodes, err = p2p.ParseBootnodes(inputSensorParams.Bootnodes)
			if err != nil {
				return fmt.Errorf("unable to parse bootnodes: %w", err)
			}
		}

		if inputSensorParams.NetworkID == 0 {
			return errors.New("network ID must be greater than zero")
		}

		inputSensorParams.forks, err = newForkSchedule(inputSensorParams, cmd.Flags().Changed("fork-id"))
		if err != nil {
			return err
		}
		log.Info().Str("fork_ids", inputSensorParams.forks.String()).Msg("Accepting peers on these fork IDs")

		inputSensorParams.privateKey, err = p2p.ParsePrivateKey(inputSensorParams.KeyFile, inputSensorParams.PrivateKey)
		if err != nil {
			return err
		}

		inputSensorParams.nat, err = nat.Parse(inputSensorParams.NAT)
		if err != nil {
			log.Error().Err(err).Msg("Failed to parse NAT")
			return err
		}

		// Signer validation only runs when rebroadcasting blocks, so the
		// heimdall flags are only required in that case.
		if inputSensorParams.ValidateBlockSigner &&
			(inputSensorParams.ShouldBroadcastBlocks || inputSensorParams.ShouldBroadcastBlockHashes) {
			if inputSensorParams.HeimdallURL == "" {
				return errors.New("--heimdall-url is required when --validate-block-signer is enabled with block broadcasting")
			}
			if inputSensorParams.ValidatorSetRefresh <= 0 {
				return errors.New("--validator-set-refresh must be greater than zero when --validate-block-signer is enabled with block broadcasting")
			}
		}
		// Validated here rather than discovered at time.NewTicker, which panics on a
		// non-positive interval -- and it would panic after the p2p ports are bound
		// and the database is open, i.e. a crash loop rather than a startup error.
		if inputSensorParams.PeerSnapshotInterval <= 0 {
			return errors.New("--peer-snapshot-interval must be greater than zero")
		}
		if inputSensorParams.ClickHouseFlushInterval <= 0 {
			return errors.New("--clickhouse-flush-interval must be greater than zero")
		}
		if inputSensorParams.ShouldWritePeerMessages && inputSensorParams.PeerMessagesInterval <= 0 {
			return errors.New("--peer-messages-interval must be greater than zero")
		}

		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()

		db, err := newDatabase(ctx)
		if err != nil {
			return err
		}
		// Drain buffered writes and release the connection on shutdown.
		defer func() {
			if cerr := db.Close(); cerr != nil {
				log.Error().Err(cerr).Msg("Failed to close database")
			}
		}()

		// Fetch the latest block which will be used later when crafting the status
		// message. This call will only be made once and stored in the head field
		// until the sensor receives a new block it can overwrite it with.
		rpcBlock, err := getLatestBlock(inputSensorParams.RPC)
		if err != nil {
			return err
		}

		head := p2p.NewBlockPacket{
			Block: rpcBlock.ToBlock(),
			TD:    rpcBlock.TotalDifficulty.ToBigInt(),
		}

		peerMetrics := p2p.NewPeerMetrics()
		metrics := p2p.NewBlockMetrics(head.Block)

		// When block rebroadcasting is enabled and signer validation is on, load
		// the validator set from Heimdall so we only rebroadcast blocks signed
		// by a known validator. The initial fetch is blocking and fatal on
		// failure so we never rebroadcast against an empty validator set.
		var validators *p2p.ValidatorSet
		if inputSensorParams.ValidateBlockSigner &&
			(inputSensorParams.ShouldBroadcastBlocks || inputSensorParams.ShouldBroadcastBlockHashes) {
			validators = p2p.NewValidatorSet(inputSensorParams.HeimdallURL, inputSensorParams.ValidatorSetRefresh)
			if err = validators.Start(ctx); err != nil {
				return fmt.Errorf("failed to load validator set from %s: %w", inputSensorParams.HeimdallURL, err)
			}
		}

		// When transaction rebroadcasting is enabled, validate transactions
		// before forwarding them so peers sending junk cannot use the sensor to
		// amplify it. Everything received is still cached and persisted.
		var txValidator *p2p.TxValidator
		broadcastingTxs := inputSensorParams.ShouldBroadcastTx || inputSensorParams.ShouldBroadcastTxHashes
		if inputSensorParams.ValidateBroadcastTxs && broadcastingTxs {
			// The signer is bound to --network-id, which is the chain ID on every
			// network this targets but is not the same field. On a chain where
			// they differ, every transaction fails sender recovery and the sensor
			// forwards nothing while reporting 100% invalid_signature -- hence the
			// log line rather than a silent assumption.
			log.Info().
				Uint64("chain_id", inputSensorParams.NetworkID).
				Uint64("min_gas_price", inputSensorParams.BroadcastMinGasPrice).
				Uint64("min_tip", inputSensorParams.BroadcastMinTip).
				Msg("Validating transactions before rebroadcast, using the network ID as the chain ID")

			txValidator, err = p2p.NewTxValidator(p2p.TxValidatorOptions{
				ChainID:     inputSensorParams.NetworkID,
				MinGasPrice: new(big.Int).SetUint64(inputSensorParams.BroadcastMinGasPrice),
				MinTip:      new(big.Int).SetUint64(inputSensorParams.BroadcastMinTip),
			})
			if err != nil {
				return fmt.Errorf("failed to create transaction validator: %w", err)
			}
		} else if !broadcastingTxs {
			log.Info().Msg("Transaction rebroadcasting is off, transaction validation flags have no effect")
		} else {
			log.Warn().Msg("Rebroadcasting transactions without validation, peers can use this sensor to amplify invalid transactions")
		}

		// Create peer connection manager for broadcasting transactions
		// and managing the global blocks cache
		conns := p2p.NewConns(p2p.ConnsOptions{
			BlocksCache:                inputSensorParams.BlocksCache,
			TxsCache:                   inputSensorParams.TxsCache,
			KnownTxsBloom:              inputSensorParams.KnownTxsBloom,
			KnownBlocksMax:             inputSensorParams.KnownBlocksMax,
			Head:                       head,
			ShouldBroadcastTx:          inputSensorParams.ShouldBroadcastTx,
			ShouldBroadcastTxHashes:    inputSensorParams.ShouldBroadcastTxHashes,
			ShouldBroadcastBlocks:      inputSensorParams.ShouldBroadcastBlocks,
			ShouldBroadcastBlockHashes: inputSensorParams.ShouldBroadcastBlockHashes,
			BroadcastWorkers:           inputSensorParams.BroadcastWorkers,
			TxBatchTimeout:             inputSensorParams.TxBatchTimeout,
			TxBroadcastQueueSize:       inputSensorParams.TxBroadcastQueueSize,
			MaxTxPacketSize:            inputSensorParams.MaxTxPacketSize,
			MaxQueuedTxs:               inputSensorParams.MaxQueuedTxs,
			ValidatorSet:               validators,
			CacheOnlyValidatedBlocks:   inputSensorParams.CacheOnlyValidatedBlocks,
			TxValidator:                txValidator,
		})

		opts := p2p.EthProtocolOptions{
			Context:                    ctx,
			Database:                   db,
			GenesisHash:                common.HexToHash(inputSensorParams.GenesisHash),
			RPC:                        inputSensorParams.RPC,
			SensorID:                   inputSensorParams.SensorID,
			NetworkID:                  inputSensorParams.NetworkID,
			Conns:                      conns,
			Forks:                      inputSensorParams.forks,
			RequestsCache:              inputSensorParams.RequestsCache,
			ParentsCache:               inputSensorParams.ParentsCache,
			ShouldBroadcastTx:          inputSensorParams.ShouldBroadcastTx,
			ShouldBroadcastTxHashes:    inputSensorParams.ShouldBroadcastTxHashes,
			ShouldBroadcastBlocks:      inputSensorParams.ShouldBroadcastBlocks,
			ShouldBroadcastBlockHashes: inputSensorParams.ShouldBroadcastBlockHashes,
		}

		config := ethp2p.Config{
			PrivateKey:     inputSensorParams.privateKey,
			BootstrapNodes: inputSensorParams.bootnodes,
			StaticNodes:    inputSensorParams.staticNodes,
			TrustedNodes:   inputSensorParams.trustedNodes,
			MaxPeers:       inputSensorParams.MaxPeers,
			ListenAddr:     fmt.Sprintf(":%d", inputSensorParams.Port),
			DiscAddr:       fmt.Sprintf(":%d", inputSensorParams.DiscoveryPort),
			DialRatio:      inputSensorParams.DialRatio,
			NAT:            inputSensorParams.nat,
			DiscoveryV4:    !inputSensorParams.NoDiscovery,
			DiscoveryV5:    !inputSensorParams.NoDiscovery,
			Protocols: []ethp2p.Protocol{
				p2p.NewEthProtocol(66, opts),
				p2p.NewEthProtocol(67, opts),
				p2p.NewEthProtocol(68, opts),
				p2p.NewEthProtocol(69, opts),
			},
		}

		server := ethp2p.Server{Config: config}

		log.Info().Str("enode", server.Self().URLv4()).Msg("Starting sensor")

		// Starting the server isn't actually a blocking call so the sensor needs to
		// have something that waits for it. This is implemented by the for {} loop
		// seen below.
		if err = server.Start(); err != nil {
			return err
		}
		sensor := database.SensorInfo{
			NodeID:    server.Self().ID().String(),
			Version:   version.Version,
			NetworkID: inputSensorParams.NetworkID,
			StartedAt: time.Now(),
		}
		// The URL is only refreshed while the server runs: once it has stopped,
		// NAT is torn down and its local record is no longer the sensor's address.
		writeSensor := func(ctx context.Context, running bool) {
			if !db.ShouldWriteSensor() {
				return
			}
			if running {
				sensor.URL = server.Self().URLv4()
			}
			sensor.SeenAt = time.Now()
			db.WriteSensor(ctx, sensor)
		}
		writeSensor(ctx, true)
		// Buffered so a slow periodic write in the loop below doesn't stall the
		// p2p server, which waits for every subscriber to take each event.
		events := make(chan *ethp2p.PeerEvent, 256)
		sub := server.SubscribeEvents(events)
		writeDroppedSession := func(event *ethp2p.PeerEvent) {
			if event.Type != ethp2p.PeerEventTypeDrop {
				return
			}
			if session, ok := conns.PeerDropped(event.Peer, event.Error); ok {
				db.WritePeerSession(ctx, session)
			}
		}

		// Runs before the database closes. The whole peer shutdown shares one
		// peerShutdownTimeout budget, so a healthy database still has time to
		// flush within a container stop's grace period; a second interrupt cuts
		// the peer shutdown short, but not the database flush that follows. The
		// command's context is already cancelled here, so the shutdown context
		// keeps its values but not its cancellation.
		defer func() {
			sctx, stopSignals := signal.NotifyContext(context.WithoutCancel(ctx), syscall.SIGINT, syscall.SIGTERM)
			defer stopSignals()
			sctx, cancel := context.WithTimeout(sctx, peerShutdownTimeout)
			defer cancel()
			// Last, so seen_at is when the sensor stopped rather than its last
			// snapshot. sctx may have run out by then; the row only needs enqueuing.
			defer writeSensor(context.WithoutCancel(ctx), false)

			conns.Close()
			if !db.ShouldWritePeerMessages() && !db.ShouldWritePeerSessions() {
				sub.Unsubscribe()
				stopServer(sctx, &server)
				return
			}
			shutdownPeers(sctx, &server, conns, sub, events, writeDroppedSession, db)
		}()

		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()

		// Peer snapshots persist on their own slower cadence: the 2s tick above is
		// cheap in-process work, but writing up to --max-peers rows every 2s is not,
		// and "who is connected now" does not need that resolution.
		peerSnapshotTicker := time.NewTicker(inputSensorParams.PeerSnapshotInterval)
		defer peerSnapshotTicker.Stop()

		// Each tick writes every connected peer's message counts since the previous
		// one; a peer's last window is written when it disconnects. A nil channel
		// never fires, so with peer messages off there is no tick.
		var peerMessagesTick <-chan time.Time
		if inputSensorParams.ShouldWritePeerMessages {
			peerMessagesTicker := time.NewTicker(inputSensorParams.PeerMessagesInterval)
			defer peerMessagesTicker.Stop()
			peerMessagesTick = peerMessagesTicker.C
		}

		if inputSensorParams.ShouldRunPprof {
			go handlePprof()
		}

		if inputSensorParams.ShouldRunPrometheus {
			go handlePrometheus()
		}

		go handleAPI(&server, conns)
		go handleRPC(conns, inputSensorParams.NetworkID)
		go handleDNSDiscovery(&server)

		for {
			select {
			case <-ticker.C:
				peers := server.Peers()
				peerMetrics.Update(peers)
				metrics.Update(conns.HeadBlock().Block, conns.OldestBlock())
				writePeers(peers)
			case <-peerSnapshotTicker.C:
				db.WritePeers(ctx, server.Peers(), time.Now())
				writeSensor(ctx, true)
			case <-peerMessagesTick:
				conns.FlushPeerMessages(ctx, time.Now())
			case <-ctx.Done():
				log.Info().Msg("Stopping sensor")
				return nil
			case event := <-events:
				log.Debug().Any("event", event).Send()
				writeDroppedSession(event)
			case err := <-sub.Err():
				log.Error().Err(err).Send()
			}
		}
	},
}

// writePeers writes the enode URLs of connected peers to the nodes file.
func writePeers(peers []*ethp2p.Peer) {
	urls := make([]string, 0, len(peers))
	for _, peer := range peers {
		urls = append(urls, peer.Node().URLv4())
	}

	if err := p2p.WritePeers(inputSensorParams.NodesFile, urls); err != nil {
		log.Error().Err(err).Msg("Failed to write nodes to file")
	}
}

// peerShutdownTimeout bounds the whole shutdown before the database closes:
// stopping the p2p server and, when peer traffic or sessions are written,
// waiting for connections to finish and for their drop events.
const peerShutdownTimeout = 5 * time.Second

// shutdownPeers stops the p2p server while still recording peer traffic and
// sessions, until ctx ends. Drop events keep being handled until every
// connection has finished and every session has had its drop event, so a peer
// that leaves on its own during shutdown keeps its reason, and the disconnects
// the sensor makes are recorded as the sensor stopping.
func shutdownPeers(ctx context.Context, server *ethp2p.Server, conns *p2p.Conns, sub event.Subscription,
	events <-chan *ethp2p.PeerEvent, writeDroppedSession func(*ethp2p.PeerEvent), db database.Database) {
	conns.BeginShutdown()

	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		for {
			select {
			case e := <-events:
				writeDroppedSession(e)
			case <-done:
				return
			}
		}
	}()

	conns.DisconnectAll()
	stopServer(ctx, server)
	running, held := conns.WaitForPeers(ctx)
	if running > 0 || held > 0 {
		log.Warn().Int64("running", running).Int("waiting_for_drop", held).
			Msg("Peers still disconnecting at shutdown; their last traffic and sessions may not be written")
	}

	close(done)
	<-exited
	sub.Unsubscribe()
	for drained := false; !drained; {
		select {
		case e := <-events:
			writeDroppedSession(e)
		default:
			drained = true
		}
	}
	for _, session := range conns.EndedSessions() {
		db.WritePeerSession(ctx, session)
	}
}

// stopServer stops the p2p server, giving up when ctx ends, because
// go-ethereum's discovery shutdown can deadlock.
func stopServer(ctx context.Context, server *ethp2p.Server) {
	done := make(chan struct{})

	go func() {
		server.Stop()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
	}
}

// handlePprof starts a server for performance profiling using pprof on the
// specified port. This allows for real-time monitoring and analysis of the
// sensor's performance. The port number is configured through
// inputSensorParams.PprofPort. An error is logged if the server fails to start.
func handlePprof() {
	// Enable mutex and block profiling to detect lock contention.
	runtime.SetMutexProfileFraction(1)
	runtime.SetBlockProfileRate(1)

	addr := fmt.Sprintf(":%d", inputSensorParams.PprofPort)
	if err := http.ListenAndServe(addr, nil); err != nil {
		log.Error().Err(err).Msg("Failed to start pprof")
	}
}

// handlePrometheus starts a server to expose Prometheus metrics at the /metrics
// endpoint. This enables Prometheus to scrape and collect metrics data for
// monitoring purposes. The port number is configured through
// inputSensorParams.PrometheusPort. An error is logged if the server fails to
// start.
func handlePrometheus() {
	http.Handle("/metrics", promhttp.Handler())
	addr := fmt.Sprintf(":%d", inputSensorParams.PrometheusPort)
	if err := http.ListenAndServe(addr, nil); err != nil {
		log.Error().Err(err).Msg("Failed to start Prometheus handler")
	}
}

// handleDNSDiscovery performs DNS-based peer discovery and adds new peers to
// the p2p server. It uses an iterator to discover peers incrementally rather
// than loading all nodes at once. Runs immediately and then hourly.
func handleDNSDiscovery(server *ethp2p.Server) {
	if len(inputSensorParams.DiscoveryDNS) == 0 {
		return
	}

	discoverPeers(server)

	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()

	for range ticker.C {
		discoverPeers(server)
	}
}

// discoverPeers performs a single DNS discovery round.
func discoverPeers(server *ethp2p.Server) {
	log.Info().
		Str("discovery-dns", inputSensorParams.DiscoveryDNS).
		Msg("Starting DNS discovery")

	client := dnsdisc.NewClient(dnsdisc.Config{})
	iter, err := client.NewIterator(inputSensorParams.DiscoveryDNS)
	if err != nil {
		log.Error().Err(err).Msg("Failed to create DNS discovery iterator")
		return
	}
	defer iter.Close()

	count := 0
	for iter.Next() {
		node := iter.Node()
		log.Debug().
			Str("enode", node.URLv4()).
			Msg("Discovered peer through DNS")

		server.AddPeer(node)
		count++
	}

	log.Info().
		Int("discovered_peers", count).
		Msg("Finished DNS discovery")
}

// newForkSchedule builds the sensor's fork schedule. With --fork-blocks or
// --fork-times it is derived from --genesis-hash and those forks, and an
// explicitly set --fork-id must be one of its fork IDs, which catches a wrong
// genesis hash or fork list. Without them, --fork-id is the only fork ID.
func newForkSchedule(params sensorParams, forkIDSet bool) (p2p.ForkSchedule, error) {
	if len(params.ForkID) != 4 {
		return p2p.ForkSchedule{}, fmt.Errorf("fork ID must be 4 bytes, got %d", len(params.ForkID))
	}
	forkID := [4]byte(params.ForkID)
	if len(params.ForkBlocks) == 0 && len(params.ForkTimes) == 0 {
		return p2p.StaticForkSchedule(forkID), nil
	}

	genesis, err := hexutil.Decode(params.GenesisHash)
	if err != nil || len(genesis) != common.HashLength {
		return p2p.ForkSchedule{}, fmt.Errorf("genesis hash must be 32 hex encoded bytes: %q", params.GenesisHash)
	}
	forks := p2p.NewForkSchedule(common.BytesToHash(genesis), toUint64s(params.ForkBlocks), toUint64s(params.ForkTimes))
	if forkIDSet && !forks.Knows(forkID) {
		return p2p.ForkSchedule{}, fmt.Errorf(
			"fork ID %x is not in the fork schedule (%s); check --genesis-hash, --fork-blocks and --fork-times", forkID, forks)
	}
	return forks, nil
}

func toUint64s(values []uint) []uint64 {
	out := make([]uint64, len(values))
	for i, v := range values {
		out[i] = uint64(v)
	}
	return out
}

// getLatestBlock will get the latest block from an RPC provider.
func getLatestBlock(url string) (*rpctypes.RawBlockResponse, error) {
	client, err := rpc.Dial(url)
	if err != nil {
		return nil, err
	}
	defer client.Close()

	var block rpctypes.RawBlockResponse
	err = client.Call(&block, "eth_getBlockByNumber", "latest", true)
	if err != nil {
		return nil, err
	}

	return &block, nil
}

// newDatabase creates and configures the appropriate database backend based
// on the sensor parameters.
func newDatabase(ctx context.Context) (database.Database, error) {
	switch inputSensorParams.Database {
	case "clickhouse":
		return database.NewClickHouse(ctx, database.ClickHouseOptions{
			DSN:                              inputSensorParams.ClickHouseDSN,
			SensorID:                         inputSensorParams.SensorID,
			ChainID:                          inputSensorParams.NetworkID,
			MaxConcurrency:                   inputSensorParams.MaxDatabaseConcurrency,
			ShouldWriteBlocks:                inputSensorParams.ShouldWriteBlocks,
			ShouldWriteBlockEvents:           inputSensorParams.ShouldWriteBlockEvents,
			ShouldWriteFirstBlockEvent:       inputSensorParams.ShouldWriteFirstBlockEvent,
			ShouldWriteTransactions:          inputSensorParams.ShouldWriteTransactions,
			ShouldWriteTransactionEvents:     inputSensorParams.ShouldWriteTransactionEvents,
			ShouldWriteFirstTransactionEvent: inputSensorParams.ShouldWriteFirstTransactionEvent,
			ShouldWritePeers:                 inputSensorParams.ShouldWritePeers,
			ShouldWritePeerMessages:          inputSensorParams.ShouldWritePeerMessages,
			ShouldWritePeerSessions:          inputSensorParams.ShouldWritePeerSessions,
			ShouldWriteSensor:                inputSensorParams.ShouldWriteSensor,
			FlushInterval:                    inputSensorParams.ClickHouseFlushInterval,
		}), nil
	case "json":
		return database.NewJSONDatabase(database.JSONDatabaseOptions{
			SensorID:                     inputSensorParams.SensorID,
			ChainID:                      inputSensorParams.NetworkID,
			MaxConcurrency:               inputSensorParams.MaxDatabaseConcurrency,
			ShouldWriteBlocks:            inputSensorParams.ShouldWriteBlocks,
			ShouldWriteBlockEvents:       inputSensorParams.ShouldWriteBlockEvents,
			ShouldWriteTransactions:      inputSensorParams.ShouldWriteTransactions,
			ShouldWriteTransactionEvents: inputSensorParams.ShouldWriteTransactionEvents,
			ShouldWritePeers:             inputSensorParams.ShouldWritePeers,
			ShouldWritePeerMessages:      inputSensorParams.ShouldWritePeerMessages,
			ShouldWritePeerSessions:      inputSensorParams.ShouldWritePeerSessions,
			ShouldWriteSensor:            inputSensorParams.ShouldWriteSensor,
		}), nil
	case "none":
		return database.NoDatabase(), nil
	case "datastore":
		return nil, errors.New("the Datastore backend has been removed; use --database=clickhouse with --clickhouse-dsn")
	default:
		return nil, fmt.Errorf("invalid database option: %s", inputSensorParams.Database)
	}
}

func init() {
	f := SensorCmd.Flags()
	f.StringVarP(&inputSensorParams.Bootnodes, "bootnodes", "b", "", "comma separated nodes used for bootstrapping")
	f.Uint64VarP(&inputSensorParams.NetworkID, "network-id", "n", 0, "filter discovered nodes by this network ID")
	flag.MarkFlagsRequired(SensorCmd, "network-id")
	// The Datastore backend is retired and --database=datastore is rejected.
	// These flags only applied to it; they are deprecated and ignored.
	f.StringVarP(&deprecatedProjectID, "project-id", "p", "", "GCP project ID")
	f.StringVarP(&deprecatedDatabaseID, "database-id", "d", "", "datastore database ID")
	flag.MarkDeprecated(SensorCmd, "project-id", "the Datastore backend is retired; use --database=clickhouse")
	flag.MarkDeprecated(SensorCmd, "database-id", "the Datastore backend is retired; use --database=clickhouse")
	f.StringVar(&inputSensorParams.ClickHouseDSN, "clickhouse-dsn", "",
		"ClickHouse DSN, e.g. clickhouse://user:pass@host:9000/sensor (used with --database=clickhouse)")
	f.DurationVar(&inputSensorParams.ClickHouseFlushInterval, "clickhouse-flush-interval", database.DefaultClickHouseFlushInterval,
		`how often to flush partially filled ClickHouse batches; lower values make rows
visible sooner but create more parts for ClickHouse to merge`)
	f.StringVarP(&inputSensorParams.SensorID, "sensor-id", "s", "", "sensor ID when writing block/tx events")
	flag.MarkFlagsRequired(SensorCmd, "sensor-id")
	f.IntVarP(&inputSensorParams.MaxPeers, "max-peers", "m", 2000, "maximum number of peers to connect to")
	f.IntVarP(&inputSensorParams.MaxDatabaseConcurrency, "max-db-concurrency", "D", 10000,
		`maximum number of concurrent database operations to perform (increasing this
will result in less chance of missing data but can significantly increase memory usage)`)
	f.BoolVarP(&inputSensorParams.ShouldWriteBlocks, "write-blocks", "B", true, "write blocks to database")
	f.BoolVar(&inputSensorParams.ShouldWriteBlockEvents, "write-block-events", true, "write block events to database")
	f.BoolVar(&inputSensorParams.ShouldWriteFirstBlockEvent, "write-first-block-event", false,
		"write one block event on first-seen only; ignored when --write-block-events is set")
	f.BoolVarP(&inputSensorParams.ShouldWriteTransactions, "write-txs", "t", true,
		`write transactions to database (this option can significantly increase CPU and memory usage)`)
	f.BoolVar(&inputSensorParams.ShouldWriteTransactionEvents, "write-tx-events", true,
		`write transaction events to database (this option can significantly increase CPU and memory usage)`)
	f.BoolVar(&inputSensorParams.ShouldWriteFirstTransactionEvent, "write-first-tx-event", false,
		"write one transaction event on first-seen only; ignored when --write-tx-events is set")
	f.BoolVar(&inputSensorParams.ShouldWritePeers, "write-peers", true, "write peers to database")
	f.DurationVar(&inputSensorParams.PeerSnapshotInterval, "peer-snapshot-interval", 30*time.Second,
		`how often to persist the connected-peer set (requires --write-peers); lower
values multiply write volume by up to --max-peers rows per tick`)
	f.BoolVar(&inputSensorParams.ShouldWritePeerMessages, "write-peer-messages", false,
		`write per-peer message counts (items, packets and payload bytes per message
type and direction) to the database every --peer-messages-interval and when a
peer disconnects`)
	f.DurationVar(&inputSensorParams.PeerMessagesInterval, "peer-messages-interval", time.Minute,
		`how often to write per-peer message counts (requires --write-peer-messages);
each write is one row per message type and direction a peer used`)
	f.BoolVar(&inputSensorParams.ShouldWritePeerSessions, "write-peer-sessions", false,
		`write a row per ended peer connection with its connect and disconnect times,
the disconnect reason, and whether the sensor, the peer, or the network ended it`)
	f.BoolVar(&inputSensorParams.ShouldWriteSensor, "write-sensor", false,
		`write sensor's own node ID, enode URL, version and network ID to database at
startup, every --peer-snapshot-interval and on shutdown, so other sensors can
tell its rows apart from peers`)
	f.BoolVar(&inputSensorParams.ShouldBroadcastTx, "broadcast-txs", false, "broadcast full transactions to peers")
	f.BoolVar(&inputSensorParams.ShouldBroadcastTxHashes, "broadcast-tx-hashes", false, "broadcast transaction hashes to peers")
	f.BoolVar(&inputSensorParams.ShouldBroadcastBlocks, "broadcast-blocks", false, "broadcast full blocks to peers")
	f.BoolVar(&inputSensorParams.ShouldBroadcastBlockHashes, "broadcast-block-hashes", false, "broadcast block hashes to peers")
	f.IntVar(&inputSensorParams.BroadcastWorkers, "broadcast-workers", 4, "number of concurrent broadcast workers")
	f.DurationVar(&inputSensorParams.TxBatchTimeout, "tx-batch-timeout", 500*time.Millisecond, "timeout for batching transactions before broadcast")
	f.IntVar(&inputSensorParams.TxBroadcastQueueSize, "tx-broadcast-queue-size", 100_000, "capacity of transaction broadcast queue")
	f.IntVar(&inputSensorParams.MaxTxPacketSize, "max-tx-packet-size", 100*1024, "target size in bytes for transaction broadcast packets")
	f.IntVar(&inputSensorParams.MaxQueuedTxs, "max-queued-txs", 4096, "maximum transaction announcements to queue per peer")
	f.BoolVar(&inputSensorParams.ValidateBlockSigner, "validate-block-signer", true, "only rebroadcast blocks signed by a validator in the heimdall validator set")
	f.BoolVar(&inputSensorParams.CacheOnlyValidatedBlocks, "cache-only-validated-blocks", true, "only cache and serve blocks signed by a known validator (unknown-signer blocks are still recorded to the database); has no effect without --validate-block-signer")
	f.StringVar(&inputSensorParams.HeimdallURL, "heimdall-url", "https://heimdall-api.polygon.technology", "heimdall REST URL for the validator set (used to validate blocks before rebroadcast)")
	f.DurationVar(&inputSensorParams.ValidatorSetRefresh, "validator-set-refresh", 5*time.Minute, "interval to refresh the validator set from heimdall")
	f.BoolVar(&inputSensorParams.ValidateBroadcastTxs, "validate-broadcast-txs", true,
		`only rebroadcast transactions that pass stateless validation (signature, chain ID, size,
intrinsic gas, fees); rejected transactions are still cached and written to the database`)
	f.Uint64Var(&inputSensorParams.BroadcastMinGasPrice, "broadcast-min-gas-price", 0,
		"minimum gas fee cap in wei a transaction must offer to be rebroadcast, matching bor's --miner.gasprice (0 to disable)")
	f.Uint64Var(&inputSensorParams.BroadcastMinTip, "broadcast-min-tip", 0,
		"minimum gas tip cap in wei a transaction must offer to be rebroadcast, matching bor's --txpool.pricelimit (0 to disable)")
	f.BoolVar(&inputSensorParams.ShouldRunPprof, "pprof", false, "run pprof server")
	f.UintVar(&inputSensorParams.PprofPort, "pprof-port", 6060, "port pprof runs on")
	f.BoolVar(&inputSensorParams.ShouldRunPrometheus, "prom", true, "run Prometheus server")
	f.UintVar(&inputSensorParams.PrometheusPort, "prom-port", 2112, "port Prometheus runs on")
	f.UintVar(&inputSensorParams.APIPort, "api-port", 8080, "port API server will listen on")
	f.UintVar(&inputSensorParams.RPCPort, "rpc-port", 8545, "port for JSON-RPC server to receive transactions")
	f.StringVarP(&inputSensorParams.KeyFile, "key-file", "k", "", "private key file (cannot be set with --key)")
	f.StringVar(&inputSensorParams.PrivateKey, "key", "", "hex-encoded private key (cannot be set with --key-file)")
	SensorCmd.MarkFlagsMutuallyExclusive("key-file", "key")
	f.IntVar(&inputSensorParams.Port, "port", 30303, "TCP network listening port")
	f.IntVar(&inputSensorParams.DiscoveryPort, "discovery-port", 30303, "UDP P2P discovery port")
	f.StringVar(&inputSensorParams.RPC, "rpc", "https://polygon-rpc.com", "RPC endpoint used to fetch latest block")
	f.BoolVar(&inputSensorParams.ProxyRPC, "proxy-rpc", false, "proxy unsupported RPC methods to the --rpc endpoint")
	f.DurationVar(&inputSensorParams.ProxyRPCTimeout, "proxy-rpc-timeout", 30*time.Second, "timeout for proxied RPC requests")
	f.StringVar(&inputSensorParams.GenesisHash, "genesis-hash", "0xa9c28ce2141b56c474f1dc504bee9b01eb1bd7d1a507580d5519d4437a97de1b", "genesis block hash")
	f.BytesHexVar(&inputSensorParams.ForkID, "fork-id", []byte{34, 213, 35, 178}, "hex encoded fork ID (omit 0x)")
	f.UintSliceVar(&inputSensorParams.ForkBlocks, "fork-blocks", nil,
		"comma separated activation blocks of every fork in the chain's fork ID, including scheduled ones; "+
			"with --genesis-hash the sensor derives its fork ID from them (see Fork IDs)")
	f.UintSliceVar(&inputSensorParams.ForkTimes, "fork-times", nil,
		"comma separated activation timestamps of every time-based fork after genesis, including scheduled ones (see --fork-blocks)")
	f.IntVar(&inputSensorParams.DialRatio, "dial-ratio", 0,
		`ratio of inbound to dialed connections (dial ratio of 2 allows 1/2 of connections to be dialed, setting to 0 defaults to 3)`)
	f.StringVar(&inputSensorParams.NAT, "nat", "any", "NAT port mapping mechanism (any|none|upnp|pmp|pmp:<IP>|extip:<IP>)")
	f.StringVar(&inputSensorParams.StaticNodesFile, "static-nodes", "", "static nodes file")
	f.StringVar(&inputSensorParams.TrustedNodesFile, "trusted-nodes", "", "trusted nodes file")
	f.DurationVar(&deprecatedTTL, "ttl", 14*24*time.Hour, "time to live")
	flag.MarkDeprecated(SensorCmd, "ttl", "it only applied to the retired Datastore backend")
	f.StringVar(&inputSensorParams.DiscoveryDNS, "discovery-dns", "", "DNS discovery ENR tree URL")
	f.StringVar(&inputSensorParams.Database, "database", "none",
		`which database to persist data to, options are:
  - clickhouse (ClickHouse, see --clickhouse-dsn)
  - json (output to stdout)
  - none (no persistence)`)
	f.BoolVar(&inputSensorParams.NoDiscovery, "no-discovery", false, "disable P2P peer discovery")
	f.IntVar(&inputSensorParams.RequestsCache.MaxSize, "max-requests", 2048, "maximum request IDs to track per peer (0 for no limit)")
	f.DurationVar(&inputSensorParams.RequestsCache.TTL, "requests-cache-ttl", 5*time.Minute, "time to live for requests cache entries (0 for no expiration)")
	f.IntVar(&inputSensorParams.ParentsCache.MaxSize, "max-parents", 1024, "maximum parent block hashes to track per peer (0 for no limit)")
	f.DurationVar(&inputSensorParams.ParentsCache.TTL, "parents-cache-ttl", 5*time.Minute, "time to live for parent hash cache entries (0 for no expiration)")
	f.IntVar(&inputSensorParams.BlocksCache.MaxSize, "max-blocks", 1024, "maximum blocks to track across all peers (0 for no limit)")
	f.DurationVar(&inputSensorParams.BlocksCache.TTL, "blocks-cache-ttl", 10*time.Minute, "time to live for block cache entries (0 for no expiration)")
	f.IntVar(&inputSensorParams.TxsCache.MaxSize, "max-txs", 32768, "maximum transactions to cache for serving to peers (0 for no limit)")
	f.DurationVar(&inputSensorParams.TxsCache.TTL, "txs-cache-ttl", 10*time.Minute, "time to live for transaction cache entries (0 for no expiration)")
	f.UintVar(&inputSensorParams.KnownTxsBloom.Size, "known-txs-bloom-size", 327680,
		`bloom filter size in bits for tracking known transactions per peer (default ~40KB per filter,
optimized for ~32K elements with ~1% false positive rate)`)
	f.UintVar(&inputSensorParams.KnownTxsBloom.HashCount, "known-txs-bloom-hashes", 7, "number of hash functions for known txs bloom filter")
	f.IntVar(&inputSensorParams.KnownBlocksMax, "max-known-blocks", 1024, "maximum block hashes to track per peer (0 for no limit)")
}
