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

// nodb is a database implementation that does nothing.
// It's useful when you want to run the sensor without persisting any data.
type nodb struct{}

// NoDatabase creates a new nodb instance.
func NoDatabase() Database {
	return &nodb{}
}

// WriteBlock does nothing.
func (n *nodb) WriteBlock(ctx context.Context, peer *enode.Node, block *types.Block, txs *bortx.Body, td *big.Int, tfs time.Time) {
}

// WriteBlockHeaders does nothing.
func (n *nodb) WriteBlockHeaders(ctx context.Context, headers []*types.Header, tfs time.Time, isParent bool) {
}

// WriteBlockEvents does nothing.
func (n *nodb) WriteBlockEvents(ctx context.Context, peer *enode.Node, anns []BlockAnnouncement, tfs time.Time) {
}

// WriteBlockHashFirstSeen does nothing.
func (n *nodb) WriteBlockHashFirstSeen(ctx context.Context, peer *enode.Node, hash common.Hash, tfsh time.Time) {
}

// WriteBlockBodyArrival does nothing.
func (n *nodb) WriteBlockBodyArrival(ctx context.Context, ann BlockAnnouncement, tfs time.Time) {
}

// WriteBlockBody does nothing.
func (n *nodb) WriteBlockBody(ctx context.Context, body *eth.BlockBody, txs *bortx.Body, ann BlockAnnouncement, tfs time.Time) {
}

// WriteTransactions does nothing.
func (n *nodb) WriteTransactions(ctx context.Context, peer *enode.Node, txs []*types.Transaction, tfs time.Time) {
}

// WriteTransactionEvents does nothing.
func (n *nodb) WriteTransactionEvents(ctx context.Context, peer *enode.Node, hashes []common.Hash, tfs time.Time) {
}

// WritePeers does nothing.
func (n *nodb) WritePeers(ctx context.Context, peers []*p2p.Peer, tls time.Time) {
}

// WritePeerMessages does nothing.
func (n *nodb) WritePeerMessages(ctx context.Context, peer *enode.Node, window PeerMessageWindow) {
}

// WritePeerSession does nothing.
func (n *nodb) WritePeerSession(ctx context.Context, session PeerSession) {
}

// WriteSensor does nothing.
func (n *nodb) WriteSensor(ctx context.Context, sensor SensorInfo) {
}

// HasBlock always returns true to avoid re-fetching.
func (n *nodb) HasBlock(ctx context.Context, hash common.Hash) bool {
	return true
}

// MaxConcurrentWrites returns 0 as no actual writes occur.
func (n *nodb) MaxConcurrentWrites() int {
	return 0
}

// ShouldWriteBlocks returns false.
func (n *nodb) ShouldWriteBlocks() bool {
	return false
}

// ShouldWriteBlockEvents returns false.
func (n *nodb) ShouldWriteBlockEvents() bool {
	return false
}

// ShouldWriteFirstBlockEvent returns false.
func (n *nodb) ShouldWriteFirstBlockEvent() bool {
	return false
}

// ShouldWriteTransactions returns false.
func (n *nodb) ShouldWriteTransactions() bool {
	return false
}

// ShouldWriteTransactionEvents returns false.
func (n *nodb) ShouldWriteTransactionEvents() bool {
	return false
}

// ShouldWriteFirstTransactionEvent returns false.
func (n *nodb) ShouldWriteFirstTransactionEvent() bool {
	return false
}

// ShouldWritePeers returns false.
func (n *nodb) ShouldWritePeers() bool {
	return false
}

// ShouldWritePeerMessages returns false.
func (n *nodb) ShouldWritePeerMessages() bool {
	return false
}

// ShouldWritePeerSessions returns false.
func (n *nodb) ShouldWritePeerSessions() bool {
	return false
}

// ShouldWriteSensor returns false.
func (n *nodb) ShouldWriteSensor() bool {
	return false
}

// NodeList returns an empty list.
func (n *nodb) NodeList(ctx context.Context, limit int) ([]string, error) {
	return []string{}, nil
}

// Close does nothing.
func (n *nodb) Close() error {
	return nil
}
