package p2p

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	ethp2p "github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/rs/zerolog/log"

	"github.com/0xPolygon/polygon-cli/p2p/database"
)

// ethMessageNames maps eth wire message codes to the names the handlers use
// when counting items, so packet and byte counts taken at the wire land on the
// same (direction, name) key as the item counts.
var ethMessageNames = map[uint64]string{
	eth.StatusMsg:                     "Status",
	eth.NewBlockHashesMsg:             "NewBlockHashes",
	eth.TransactionsMsg:               "Transactions",
	eth.GetBlockHeadersMsg:            "GetBlockHeaders",
	eth.BlockHeadersMsg:               "BlockHeaders",
	eth.GetBlockBodiesMsg:             "GetBlockBodies",
	eth.BlockBodiesMsg:                "BlockBodies",
	eth.NewBlockMsg:                   "NewBlock",
	eth.NewPooledTransactionHashesMsg: "NewPooledTransactionHashes",
	eth.GetPooledTransactionsMsg:      "GetPooledTransactions",
	eth.PooledTransactionsMsg:         "PooledTransactions",
	0x0d:                              "GetNodeData",
	0x0e:                              "NodeData",
	eth.GetReceiptsMsg:                "GetReceipts",
	eth.ReceiptsMsg:                   "Receipts",
	eth.BlockRangeUpdateMsg:           "BlockRangeUpdate",
}

// ethMessageName returns the name of an eth message code. Codes the sensor
// doesn't know are named by their hex value so they are still recorded.
func ethMessageName(code uint64) string {
	if name, ok := ethMessageNames[code]; ok {
		return name
	}
	return fmt.Sprintf("Unknown(0x%02x)", code)
}

// peerTraffic accumulates per-message counts for one connection between
// flushes. Each take returns the counts since the previous take and starts a
// new window, so consecutive windows never overlap and a final take on
// disconnect covers exactly the remainder.
//
// Window bounds are kept at millisecond precision, the precision they are
// stored at. A window's start is part of the row key, so two windows of a
// connection must never start in the same millisecond.
type peerTraffic struct {
	mu     sync.Mutex
	start  time.Time
	counts map[database.PeerMessageKey]database.MessageCounts
	done   bool
}

func newPeerTraffic(start time.Time) *peerTraffic {
	return &peerTraffic{
		start:  start.Truncate(time.Millisecond),
		counts: make(map[database.PeerMessageKey]database.MessageCounts),
	}
}

// addMessages records items carried by a message, e.g. the hashes in an
// announcement, as counted by the message handlers. A nil peerTraffic, used when
// peer messages aren't being written, counts nothing.
func (t *peerTraffic) addMessages(direction Direction, name string, n uint64) {
	if t == nil {
		return
	}
	key := database.PeerMessageKey{Direction: string(direction), Name: name}
	t.mu.Lock()
	defer t.mu.Unlock()
	counts := t.counts[key]
	counts.Messages += n
	t.counts[key] = counts
}

// addPacket records one wire message and its payload size.
func (t *peerTraffic) addPacket(direction Direction, code uint64, size uint32) {
	key := database.PeerMessageKey{Direction: string(direction), Name: ethMessageName(code)}
	t.mu.Lock()
	defer t.mu.Unlock()
	counts := t.counts[key]
	counts.Packets++
	counts.Bytes += uint64(size)
	t.counts[key] = counts
}

// take returns the counts since the previous take, ending the window at end.
// It returns false, leaving the counts for the next take, when the window would
// not end at least a millisecond after it started, which happens when a flush
// races a connection that has just started. The final take, made once the
// connection has ended, always returns the remainder; later takes return false.
// A nil peerTraffic, used when peer messages aren't being written, has nothing
// to take.
func (t *peerTraffic) take(end time.Time, final bool) (database.PeerMessageWindow, bool) {
	if t == nil {
		return database.PeerMessageWindow{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done {
		return database.PeerMessageWindow{}, false
	}
	end = end.Truncate(time.Millisecond)
	if !end.After(t.start) {
		if !final {
			return database.PeerMessageWindow{}, false
		}
		end = t.start
	}
	window := database.PeerMessageWindow{Start: t.start, End: end, Counts: t.counts}
	t.start = end
	t.counts = make(map[database.PeerMessageKey]database.MessageCounts, len(window.Counts))
	t.done = final
	return window, true
}

// trafficRW counts every wire message read from or written to a peer, including
// the status handshake and message codes the sensor doesn't handle. Sent
// messages are counted when the write is attempted, like the handlers' item
// counts, so a row's messages and packets agree even if the connection fails
// mid-write.
type trafficRW struct {
	ethp2p.MsgReadWriter
	traffic *peerTraffic
}

func (rw *trafficRW) ReadMsg() (ethp2p.Msg, error) {
	msg, err := rw.MsgReadWriter.ReadMsg()
	if err == nil {
		rw.traffic.addPacket(MsgReceived, msg.Code, msg.Size)
	}
	return msg, err
}

func (rw *trafficRW) WriteMsg(msg ethp2p.Msg) error {
	rw.traffic.addPacket(MsgSent, msg.Code, msg.Size)
	return rw.MsgReadWriter.WriteMsg(msg)
}

// maxEndedSessions bounds the sessions waiting for their drop event. The p2p
// server reports every drop right after the protocol returns, so the set only
// grows if those events stop being read.
const maxEndedSessions = 10_000

// discReasons holds the devp2p disconnect reason strings. Once a peer's
// protocols are running, the p2p server reports one of these as the drop reason
// when the peer sent it, or when the server itself disconnects the peer, which
// only happens while the sensor is stopping (see EndedSessions). A code with no
// name is reported as unknownDiscReason followed by the code.
var discReasons = func() map[string]struct{} {
	reasons := make(map[string]struct{})
	for r := ethp2p.DiscReason(0); r <= ethp2p.DiscSubprotocolError; r++ {
		reasons[r.Error()] = struct{}{}
	}
	return reasons
}()

const unknownDiscReason = "unknown disconnect reason "

// disconnectInitiator works out who ended a session from the error the eth
// protocol returned and the reason the p2p server reported for the drop. The
// server reports whichever came first, so the sensor ended the session only if
// the reason is its own error: a handler that fails because the peer already
// disconnected (a write after the connection closed) returns an error too, but
// the reason is then the peer's disconnect or the network error.
//
// The drop event carries the reason only as text, so the sources are told apart
// by it. The one overlap is a sensor error that is itself a disconnect reason
// (the status exchange timing out returns "read timeout"): if the peer sent that
// same reason at the same moment, the session is credited to the sensor.
func disconnectInitiator(protocolErr error, reason string) string {
	if protocolErr != nil && !errors.Is(protocolErr, io.EOF) && reason == protocolErr.Error() {
		return database.SessionInitiatorSensor
	}
	if _, ok := discReasons[reason]; ok || strings.HasPrefix(reason, unknownDiscReason) {
		return database.SessionInitiatorPeer
	}
	return database.SessionInitiatorNetwork
}

type endedSession struct {
	session     database.PeerSession
	protocolErr error
}

// endedSessions holds sessions until their drop event arrives. A peer can
// reconnect before its previous drop is reported, so each node keeps a queue.
type endedSessions struct {
	mu       sync.Mutex
	sessions map[string][]endedSession
	count    int
}

func newEndedSessions() *endedSessions {
	return &endedSessions{sessions: make(map[string][]endedSession)}
}

func (e *endedSessions) add(session database.PeerSession, protocolErr error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.count >= maxEndedSessions {
		log.Warn().Str("node_id", session.NodeID).Msg("Too many sessions waiting for a drop event; not recording this one")
		return
	}
	e.sessions[session.NodeID] = append(e.sessions[session.NodeID], endedSession{session, protocolErr})
	e.count++
}

// drain removes and returns every held session.
func (e *endedSessions) drain() []endedSession {
	e.mu.Lock()
	defer e.mu.Unlock()
	var all []endedSession
	for _, queue := range e.sessions {
		all = append(all, queue...)
	}
	e.sessions = make(map[string][]endedSession)
	e.count = 0
	return all
}

func (e *endedSessions) take(nodeID string) (endedSession, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	queue := e.sessions[nodeID]
	if len(queue) == 0 {
		return endedSession{}, false
	}
	if len(queue) == 1 {
		delete(e.sessions, nodeID)
	} else {
		e.sessions[nodeID] = queue[1:]
	}
	e.count--
	return queue[0], true
}

// finish records the connection's last traffic window and holds its session
// until the p2p server reports the disconnect reason (see Conns.PeerDropped).
// Connections that never completed the status exchange, mostly peers of other
// networks, record nothing: they are never peers of the sensor, and discovery
// produces them continuously.
func (c *conn) finish(ctx context.Context, protocolErr error) {
	if !c.statusDone {
		return
	}
	end := time.Now()
	if window, ok := c.messages.window.take(end, true); ok {
		c.db.WritePeerMessages(ctx, c.node, window)
	}
	if c.db.ShouldWritePeerSessions() {
		c.conns.ended.add(database.PeerSession{
			NodeID:         c.node.ID().String(),
			Name:           c.peer.Fullname(),
			URL:            c.peerURL,
			Inbound:        c.peer.Inbound(),
			EthVersion:     c.version,
			ConnectedAt:    c.connectedAt,
			DisconnectedAt: end,
		}, protocolErr)
	}
}

// FlushPeerMessages writes each connected peer's traffic since its previous
// flush. Peers still in the status exchange aren't in the set yet; their
// traffic is in their first window after they join it, or in their final one.
func (c *Conns) FlushPeerMessages(ctx context.Context, now time.Time) {
	for _, cn := range c.snapshotPeers() {
		if window, ok := cn.messages.window.take(now, false); ok {
			cn.db.WritePeerMessages(ctx, cn.node, window)
		}
	}
}

// PeerDropped completes the oldest ended session for a peer with the reason
// the p2p server gave when it dropped the peer (PeerEvent.Error), and returns
// it for writing. It returns false for peers that never ran the eth protocol,
// or when sessions aren't being recorded.
func (c *Conns) PeerDropped(id enode.ID, reason string) (database.PeerSession, bool) {
	ended, ok := c.ended.take(id.String())
	if !ok {
		return database.PeerSession{}, false
	}
	session := ended.session
	session.Reason = reason
	session.Initiator = disconnectInitiator(ended.protocolErr, reason)
	return session, true
}

// SessionReasonSensorStopped is the reason recorded for sessions the sensor
// ended by shutting down.
const SessionReasonSensorStopped = "sensor stopped"

// EndedSessions returns the sessions still waiting for a drop event, as ended
// by the sensor. Call it once the p2p server has stopped, its connections have
// finished (see WaitForPeers) and the drop events already received have been
// handled: the server disconnects every peer as it stops, after the sensor has
// stopped reading drop events, so without this the sessions open at shutdown
// would never be written.
func (c *Conns) EndedSessions() []database.PeerSession {
	ended := c.ended.drain()
	sessions := make([]database.PeerSession, 0, len(ended))
	for _, e := range ended {
		session := e.session
		session.Initiator = database.SessionInitiatorSensor
		session.Reason = SessionReasonSensorStopped
		sessions = append(sessions, session)
	}
	return sessions
}

// peerShutdownPoll is how often WaitForPeers checks for running connections.
const peerShutdownPoll = 10 * time.Millisecond

// WaitForPeers waits up to timeout for every eth protocol connection to finish,
// so each has recorded its last traffic window and session, and returns how many
// are still running.
func (c *Conns) WaitForPeers(timeout time.Duration) int64 {
	deadline := time.Now().Add(timeout)
	for {
		n := c.running.Load()
		if n == 0 || !time.Now().Before(deadline) {
			return n
		}
		time.Sleep(peerShutdownPoll)
	}
}
