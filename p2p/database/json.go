package database

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/rs/zerolog/log"

	"github.com/0xPolygon/polygon-cli/p2p/bortx"
)

// JSONDatabase outputs data as JSON to stdout.
// Each record is output as a single line of JSON (newline-delimited JSON).
type JSONDatabase struct {
	sensorID                     string
	chainID                      *big.Int
	shouldWriteBlocks            bool
	shouldWriteBlockEvents       bool
	shouldWriteTransactions      bool
	shouldWriteTransactionEvents bool
	shouldWritePeers             bool
	shouldWritePeerMessages      bool
	shouldWritePeerSessions      bool
	shouldWriteSensor            bool
}

// JSONDatabaseOptions is used when creating a NewJSONDatabase.
type JSONDatabaseOptions struct {
	SensorID                     string
	ChainID                      uint64
	MaxConcurrency               int
	ShouldWriteBlocks            bool
	ShouldWriteBlockEvents       bool
	ShouldWriteTransactions      bool
	ShouldWriteTransactionEvents bool
	ShouldWritePeers             bool
	ShouldWritePeerMessages      bool
	ShouldWritePeerSessions      bool
	ShouldWriteSensor            bool
}

// NewJSONDatabase creates a new JSONDatabase instance.
func NewJSONDatabase(opts JSONDatabaseOptions) Database {
	return &JSONDatabase{
		sensorID:                     opts.SensorID,
		chainID:                      new(big.Int).SetUint64(opts.ChainID),
		shouldWriteBlocks:            opts.ShouldWriteBlocks,
		shouldWriteBlockEvents:       opts.ShouldWriteBlockEvents,
		shouldWriteTransactions:      opts.ShouldWriteTransactions,
		shouldWriteTransactionEvents: opts.ShouldWriteTransactionEvents,
		shouldWritePeers:             opts.ShouldWritePeers,
		shouldWritePeerMessages:      opts.ShouldWritePeerMessages,
		shouldWritePeerSessions:      opts.ShouldWritePeerSessions,
		shouldWriteSensor:            opts.ShouldWriteSensor,
	}
}

// JSONBlock represents a block in JSON format.
type JSONBlock struct {
	Type            string    `json:"type"`
	SensorID        string    `json:"sensor_id"`
	Hash            string    `json:"hash"`
	ParentHash      string    `json:"parent_hash"`
	Number          uint64    `json:"number"`
	Timestamp       uint64    `json:"timestamp"`
	GasLimit        uint64    `json:"gas_limit"`
	GasUsed         uint64    `json:"gas_used"`
	Difficulty      string    `json:"difficulty,omitempty"`
	TotalDifficulty string    `json:"total_difficulty,omitempty"`
	BaseFee         string    `json:"base_fee,omitempty"`
	TxCount         int       `json:"tx_count"`
	UncleCount      int       `json:"uncle_count"`
	TimeFirstSeen   time.Time `json:"time_first_seen"`
	IsParent        bool      `json:"is_parent"`
}

// JSONBlockEvent represents a block event in JSON format.
type JSONBlockEvent struct {
	Type      string    `json:"type"`
	SensorID  string    `json:"sensor_id"`
	PeerID    string    `json:"peer_id"`
	Hash      string    `json:"hash"`
	Number    uint64    `json:"number,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// JSONBlockHashFirstSeen represents a block hash announcement in JSON format.
type JSONBlockHashFirstSeen struct {
	Type          string    `json:"type"`
	SensorID      string    `json:"sensor_id"`
	Hash          string    `json:"hash"`
	TimeFirstSeen time.Time `json:"time_first_seen"`
}

// JSONTransaction represents a transaction in JSON format.
type JSONTransaction struct {
	Type          string    `json:"type"`
	SensorID      string    `json:"sensor_id"`
	Hash          string    `json:"hash"`
	From          string    `json:"from,omitempty"`
	To            string    `json:"to,omitempty"`
	Value         string    `json:"value"`
	Gas           uint64    `json:"gas"`
	GasPrice      string    `json:"gas_price"`
	GasFeeCap     string    `json:"gas_fee_cap,omitempty"`
	GasTipCap     string    `json:"gas_tip_cap,omitempty"`
	Nonce         uint64    `json:"nonce"`
	TxType        uint8     `json:"tx_type"`
	TimeFirstSeen time.Time `json:"time_first_seen"`
}

// JSONTransactionEvent represents a transaction event in JSON format.
type JSONTransactionEvent struct {
	Type      string    `json:"type"`
	SensorID  string    `json:"sensor_id"`
	PeerID    string    `json:"peer_id"`
	Hash      string    `json:"hash"`
	Timestamp time.Time `json:"timestamp"`
}

// JSONPeer represents a peer in JSON format.
type JSONPeer struct {
	Type         string    `json:"type"`
	SensorID     string    `json:"sensor_id"`
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	URL          string    `json:"url"`
	Caps         []string  `json:"caps"`
	TimeLastSeen time.Time `json:"time_last_seen"`
}

// JSONPeerMessages is one message type in one direction over a traffic window.
type JSONPeerMessages struct {
	Type        string    `json:"type"`
	SensorID    string    `json:"sensor_id"`
	NodeID      string    `json:"node_id"`
	WindowStart time.Time `json:"window_start"`
	WindowEnd   time.Time `json:"window_end"`
	Direction   string    `json:"direction"`
	Msg         string    `json:"msg"`
	Messages    uint64    `json:"messages"`
	Packets     uint64    `json:"packets"`
	Bytes       uint64    `json:"bytes"`
}

// JSONPeerSession is an ended peer session.
type JSONPeerSession struct {
	Type           string    `json:"type"`
	SensorID       string    `json:"sensor_id"`
	NodeID         string    `json:"node_id"`
	Name           string    `json:"name"`
	URL            string    `json:"url"`
	Inbound        bool      `json:"inbound"`
	EthVersion     uint      `json:"eth_version"`
	ConnectedAt    time.Time `json:"connected_at"`
	DisconnectedAt time.Time `json:"disconnected_at"`
	Initiator      string    `json:"initiator"`
	Reason         string    `json:"reason"`
}

// JSONSensor is the sensor's own identity.
type JSONSensor struct {
	Type      string    `json:"type"`
	SensorID  string    `json:"sensor_id"`
	NodeID    string    `json:"node_id"`
	URL       string    `json:"url"`
	Version   string    `json:"version"`
	NetworkID uint64    `json:"network_id"`
	StartedAt time.Time `json:"started_at"`
	SeenAt    time.Time `json:"seen_at"`
}

// Write safely outputs JSON to stdout.
func (j *JSONDatabase) Write(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		log.Error().Err(err).Msg("Failed to marshal JSON")
		return
	}

	_, _ = fmt.Fprintln(os.Stdout, string(data))
}

// WriteBlock writes the block and the block event as JSON.
func (j *JSONDatabase) WriteBlock(_ context.Context, peer *enode.Node, block *types.Block, txs *bortx.Body, td *big.Int, tfs time.Time) {
	j.writeBlockEvent(peer, block, tfs)
	j.writeBlock(block, txs, td, tfs)
}

func (j *JSONDatabase) writeBlockEvent(peer *enode.Node, block *types.Block, tfs time.Time) {
	if !j.ShouldWriteBlockEvents() || peer == nil {
		return
	}

	event := JSONBlockEvent{
		Type:      "block_event",
		SensorID:  j.sensorID,
		PeerID:    peer.URLv4(),
		Hash:      block.Hash().Hex(),
		Timestamp: tfs,
	}

	j.Write(event)
}

func (j *JSONDatabase) writeBlock(block *types.Block, txs *bortx.Body, td *big.Int, tfs time.Time) {
	if !j.ShouldWriteBlocks() {
		return
	}

	jsonBlock := JSONBlock{
		Type:            "block",
		SensorID:        j.sensorID,
		Hash:            block.Hash().Hex(),
		ParentHash:      block.ParentHash().Hex(),
		Number:          block.NumberU64(),
		Timestamp:       block.Time(),
		GasLimit:        block.GasLimit(),
		GasUsed:         block.GasUsed(),
		Difficulty:      block.Difficulty().String(),
		TotalDifficulty: td.String(),
		TxCount:         len(txs.Hashes),
		UncleCount:      len(block.Uncles()),
		TimeFirstSeen:   tfs,
	}

	if block.BaseFee() != nil {
		jsonBlock.BaseFee = block.BaseFee().String()
	}

	j.Write(jsonBlock)
}

// WriteBlockHeaders writes the block headers as JSON.
// The isParent parameter indicates if these headers were fetched as parent blocks.
func (j *JSONDatabase) WriteBlockHeaders(ctx context.Context, headers []*types.Header, tfs time.Time, isParent bool) {
	if !j.ShouldWriteBlocks() {
		return
	}

	for _, header := range headers {
		block := JSONBlock{
			Type:          "block_header",
			SensorID:      j.sensorID,
			Hash:          header.Hash().Hex(),
			ParentHash:    header.ParentHash.Hex(),
			Number:        header.Number.Uint64(),
			Timestamp:     header.Time,
			GasLimit:      header.GasLimit,
			GasUsed:       header.GasUsed,
			Difficulty:    header.Difficulty.String(),
			TimeFirstSeen: tfs,
			IsParent:      isParent,
		}

		if header.BaseFee != nil {
			block.BaseFee = header.BaseFee.String()
		}

		j.Write(block)
	}
}

// WriteBlockEvents writes the block events as JSON.
func (j *JSONDatabase) WriteBlockEvents(ctx context.Context, peer *enode.Node, anns []BlockAnnouncement, tfs time.Time) {
	if peer == nil || len(anns) == 0 {
		return
	}

	for _, ann := range anns {
		event := JSONBlockEvent{
			Type:      "block_hash",
			SensorID:  j.sensorID,
			PeerID:    peer.URLv4(),
			Hash:      ann.Hash.Hex(),
			Number:    ann.Number,
			Timestamp: tfs,
		}

		j.Write(event)
	}
}

// WriteBlockHashFirstSeen writes a partial block entry with just the hash
// first seen time. For JSON output, this writes a separate record type.
func (j *JSONDatabase) WriteBlockHashFirstSeen(ctx context.Context, peer *enode.Node, hash common.Hash, tfsh time.Time) {
	if !j.ShouldWriteBlocks() {
		return
	}

	j.Write(JSONBlockHashFirstSeen{
		Type:          "block_hash_first_seen",
		SensorID:      j.sensorID,
		Hash:          hash.Hex(),
		TimeFirstSeen: tfsh,
	})
}

// WriteBlockBodyArrival does nothing. The JSON backend records a body only once
// it has been checked against its header, in WriteBlockBody, which carries the
// time the body arrived; a body that fails the check or whose header never
// arrives is not recorded.
func (j *JSONDatabase) WriteBlockBodyArrival(ctx context.Context, ann BlockAnnouncement, tfs time.Time) {
}

// WriteBlockBody writes the block body as JSON.
func (j *JSONDatabase) WriteBlockBody(ctx context.Context, body *eth.BlockBody, txs *bortx.Body, ann BlockAnnouncement, tfs time.Time) {
	hash := ann.Hash
	if !j.ShouldWriteBlocks() {
		return
	}

	jsonBody := map[string]any{
		"type":            "block_body",
		"sensor_id":       j.sensorID,
		"hash":            hash.Hex(),
		"tx_count":        len(txs.Hashes),
		"uncle_count":     body.Uncles.Len(),
		"time_first_seen": tfs,
	}

	j.Write(jsonBody)
}

// WriteTransactions writes the transactions and transaction events as JSON.
func (j *JSONDatabase) WriteTransactions(_ context.Context, peer *enode.Node, txs []*types.Transaction, tfs time.Time) {
	j.writeTxs(txs, tfs)
}

func (j *JSONDatabase) writeTxs(txs []*types.Transaction, tfs time.Time) {
	if !j.ShouldWriteTransactions() {
		return
	}

	for _, tx := range txs {
		chainID := tx.ChainId()
		if tx.ChainId() == nil || tx.ChainId().Sign() <= 0 {
			chainID = j.chainID
		}

		var from string
		addr, err := types.Sender(types.LatestSignerForChainID(chainID), tx)
		if err == nil {
			from = addr.Hex()
		}

		jsonTx := JSONTransaction{
			Type:          "transaction",
			SensorID:      j.sensorID,
			Hash:          tx.Hash().Hex(),
			From:          from,
			Value:         tx.Value().String(),
			Gas:           tx.Gas(),
			GasPrice:      tx.GasPrice().String(),
			GasFeeCap:     tx.GasFeeCap().String(),
			GasTipCap:     tx.GasTipCap().String(),
			Nonce:         tx.Nonce(),
			TxType:        tx.Type(),
			TimeFirstSeen: tfs,
		}

		if tx.To() != nil {
			jsonTx.To = tx.To().Hex()
		}

		j.Write(jsonTx)
	}
}

func (j *JSONDatabase) WriteTransactionEvents(ctx context.Context, peer *enode.Node, hashes []common.Hash, tfs time.Time) {
	if peer == nil || len(hashes) == 0 {
		return
	}

	for _, hash := range hashes {
		event := JSONTransactionEvent{
			Type:      "transaction_event",
			SensorID:  j.sensorID,
			PeerID:    peer.URLv4(),
			Hash:      hash.Hex(),
			Timestamp: tfs,
		}

		j.Write(event)
	}
}

// WritePeers writes the connected peers as JSON.
func (j *JSONDatabase) WritePeers(ctx context.Context, peers []*p2p.Peer, tls time.Time) {
	if !j.ShouldWritePeers() {
		return
	}

	for _, peer := range peers {
		jsonPeer := JSONPeer{
			Type:         "peer",
			SensorID:     j.sensorID,
			ID:           peer.ID().String(),
			Name:         peer.Fullname(),
			URL:          peer.Node().URLv4(),
			Caps:         peer.Info().Caps,
			TimeLastSeen: tls,
		}

		j.Write(jsonPeer)
	}
}

// WritePeerMessages writes one JSON record per message type in the window.
func (j *JSONDatabase) WritePeerMessages(ctx context.Context, peer *enode.Node, window PeerMessageWindow) {
	if !j.ShouldWritePeerMessages() {
		return
	}

	nodeID := peer.ID().String()
	for key, counts := range window.Counts {
		j.Write(JSONPeerMessages{
			Type:        "peer_messages",
			SensorID:    j.sensorID,
			NodeID:      nodeID,
			WindowStart: window.Start,
			WindowEnd:   window.End,
			Direction:   key.Direction,
			Msg:         key.Name,
			Messages:    counts.Messages,
			Packets:     counts.Packets,
			Bytes:       counts.Bytes,
		})
	}
}

// WritePeerSession writes an ended peer session as JSON.
func (j *JSONDatabase) WritePeerSession(ctx context.Context, session PeerSession) {
	if !j.ShouldWritePeerSessions() {
		return
	}

	j.Write(JSONPeerSession{
		Type:           "peer_session",
		SensorID:       j.sensorID,
		NodeID:         session.NodeID,
		Name:           session.Name,
		URL:            session.URL,
		Inbound:        session.Inbound,
		EthVersion:     session.EthVersion,
		ConnectedAt:    session.ConnectedAt,
		DisconnectedAt: session.DisconnectedAt,
		Initiator:      session.Initiator,
		Reason:         session.Reason,
	})
}

// WriteSensor writes the sensor's own identity as JSON.
func (j *JSONDatabase) WriteSensor(ctx context.Context, sensor SensorInfo) {
	if !j.ShouldWriteSensor() {
		return
	}

	j.Write(JSONSensor{
		Type:      "sensor",
		SensorID:  j.sensorID,
		NodeID:    sensor.NodeID,
		URL:       sensor.URL,
		Version:   sensor.Version,
		NetworkID: sensor.NetworkID,
		StartedAt: sensor.StartedAt,
		SeenAt:    sensor.SeenAt,
	})
}

// HasBlock always returns true to avoid unnecessary parent block fetching for JSON output.
func (j *JSONDatabase) HasBlock(ctx context.Context, hash common.Hash) bool {
	return false
}

// MaxConcurrentWrites returns the max concurrency.
func (j *JSONDatabase) MaxConcurrentWrites() int {
	return 1
}

// ShouldWriteBlocks returns the configured value.
func (j *JSONDatabase) ShouldWriteBlocks() bool {
	return j.shouldWriteBlocks
}

// ShouldWriteBlockEvents returns the configured value.
func (j *JSONDatabase) ShouldWriteBlockEvents() bool {
	return j.shouldWriteBlockEvents
}

// ShouldWriteFirstBlockEvent returns false for JSON database.
func (j *JSONDatabase) ShouldWriteFirstBlockEvent() bool {
	return false
}

// ShouldWriteTransactions returns the configured value.
func (j *JSONDatabase) ShouldWriteTransactions() bool {
	return j.shouldWriteTransactions
}

// ShouldWriteFirstTransactionEvent returns false for JSON database.
func (j *JSONDatabase) ShouldWriteFirstTransactionEvent() bool {
	return false
}

// ShouldWriteTransactionEvents returns the configured value.
func (j *JSONDatabase) ShouldWriteTransactionEvents() bool {
	return j.shouldWriteTransactionEvents
}

// ShouldWritePeers returns the configured value.
func (j *JSONDatabase) ShouldWritePeers() bool {
	return j.shouldWritePeers
}

// ShouldWritePeerMessages returns the configured value.
func (j *JSONDatabase) ShouldWritePeerMessages() bool {
	return j.shouldWritePeerMessages
}

// ShouldWritePeerSessions returns the configured value.
func (j *JSONDatabase) ShouldWritePeerSessions() bool {
	return j.shouldWritePeerSessions
}

// ShouldWriteSensor returns the configured value.
func (j *JSONDatabase) ShouldWriteSensor() bool {
	return j.shouldWriteSensor
}

// NodeList returns an empty list as JSON database doesn't store nodes.
func (j *JSONDatabase) NodeList(ctx context.Context, limit int) ([]string, error) {
	return []string{}, nil
}

// Close does nothing; records are written to stdout unbuffered.
func (j *JSONDatabase) Close() error {
	return nil
}
