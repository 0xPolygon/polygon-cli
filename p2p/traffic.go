package p2p

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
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

// ethMessageCodes is the reverse of ethMessageNames, so item counts reported by
// name land on the same counters as the wire counts for that code.
var ethMessageCodes = func() map[string]uint64 {
	codes := make(map[string]uint64, len(ethMessageNames))
	for code, name := range ethMessageNames {
		codes[name] = code
	}
	return codes
}()

// ethMessageName returns the name of an eth message code. Codes the sensor
// doesn't know are named by their hex value so they are still recorded.
func ethMessageName(code uint64) string {
	if name, ok := ethMessageNames[code]; ok {
		return name
	}
	return fmt.Sprintf("Unknown(0x%02x)", code)
}

// countedCodes is the number of message codes with their own lock-free
// counters. The p2p server only delivers codes below the negotiated protocol's
// length (at most 18 for the eth versions the sensor speaks), so in practice
// every message has one; anything else is counted under the lock.
const countedCodes = 32

// directions are the two traffic directions, in counter index order.
var directions = [2]Direction{MsgReceived, MsgSent}

func directionIndex(d Direction) int {
	if d == MsgSent {
		return 1
	}
	return 0
}

type messageCounters struct {
	messages, packets, bytes atomic.Uint64
}

// peerTraffic accumulates per-message counts for one connection between
// flushes. Each take returns the counts since the previous take and starts a
// new window, so consecutive windows never overlap and a final take on
// disconnect covers exactly the remainder.
//
// Counting is lock-free: every packet and handler adds to atomic counters
// indexed by direction and message code. take swaps each counter to zero, so
// a message counted while a take is running lands in that window or the next,
// and is never lost; its packet and its bytes may be split across the two.
//
// Window bounds are kept at millisecond precision, the precision they are
// stored at. A window's start is part of the row key, so two windows of a
// connection must never start in the same millisecond.
type peerTraffic struct {
	counts [len(directions)][countedCodes]messageCounters

	mu    sync.Mutex
	start time.Time
	done  bool
	// other holds counts for names and codes without a counter above.
	other map[database.PeerMessageKey]database.MessageCounts
}

func newPeerTraffic(start time.Time) *peerTraffic {
	return &peerTraffic{
		start: start.Truncate(time.Millisecond),
		other: make(map[database.PeerMessageKey]database.MessageCounts),
	}
}

func (t *peerTraffic) addOther(key database.PeerMessageKey, add database.MessageCounts) {
	t.mu.Lock()
	defer t.mu.Unlock()
	counts := t.other[key]
	counts.Messages += add.Messages
	counts.Packets += add.Packets
	counts.Bytes += add.Bytes
	t.other[key] = counts
}

// addMessages records items carried by a message, e.g. the hashes in an
// announcement, as counted by the message handlers. A nil peerTraffic, used when
// peer messages aren't being written, counts nothing.
func (t *peerTraffic) addMessages(direction Direction, name string, n uint64) {
	if t == nil {
		return
	}
	if code, ok := ethMessageCodes[name]; ok && code < countedCodes {
		t.counts[directionIndex(direction)][code].messages.Add(n)
		return
	}
	t.addOther(database.PeerMessageKey{Direction: string(direction), Name: name}, database.MessageCounts{Messages: n})
}

// addPacket records one wire message and its payload size. A nil peerTraffic
// counts nothing.
func (t *peerTraffic) addPacket(direction Direction, code uint64, size uint32) {
	if t == nil {
		return
	}
	if code < countedCodes {
		c := &t.counts[directionIndex(direction)][code]
		c.packets.Add(1)
		c.bytes.Add(uint64(size))
		return
	}
	t.addOther(database.PeerMessageKey{Direction: string(direction), Name: ethMessageName(code)},
		database.MessageCounts{Packets: 1, Bytes: uint64(size)})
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

	counts := t.other
	t.other = make(map[database.PeerMessageKey]database.MessageCounts)
	for i, direction := range directions {
		for code := range t.counts[i] {
			c := &t.counts[i][code]
			mc := database.MessageCounts{
				Messages: c.messages.Swap(0),
				Packets:  c.packets.Swap(0),
				Bytes:    c.bytes.Swap(0),
			}
			if mc == (database.MessageCounts{}) {
				continue
			}
			key := database.PeerMessageKey{Direction: string(direction), Name: ethMessageName(uint64(code))}
			prev := counts[key]
			mc.Messages += prev.Messages
			mc.Packets += prev.Packets
			mc.Bytes += prev.Bytes
			counts[key] = mc
		}
	}

	window := database.PeerMessageWindow{Start: t.start, End: end, Counts: counts}
	t.start = end
	t.done = final
	return window, true
}

// writeError marks an error from writing a message to the peer, so it is never
// mistaken for the sensor rejecting the peer: when a write fails, the p2p server
// reports that same error as the drop reason, and the handler that made the
// write returns it too.
type writeError struct{ err error }

func (e *writeError) Error() string { return e.err.Error() }
func (e *writeError) Unwrap() error { return e.err }

// connRW wraps a peer's message stream. It marks write errors (see writeError)
// and, when traffic is non-nil, counts every wire message read from or written
// to the peer, including the status handshake and message codes the sensor
// doesn't handle. Sent messages are counted when the write is attempted, like
// the handlers' item counts, so a row's messages and packets agree even if the
// connection fails mid-write.
type connRW struct {
	ethp2p.MsgReadWriter
	traffic *peerTraffic
}

func (rw *connRW) ReadMsg() (ethp2p.Msg, error) {
	msg, err := rw.MsgReadWriter.ReadMsg()
	if err == nil {
		rw.traffic.addPacket(MsgReceived, msg.Code, msg.Size)
	}
	return msg, err
}

func (rw *connRW) WriteMsg(msg ethp2p.Msg) error {
	rw.traffic.addPacket(MsgSent, msg.Code, msg.Size)
	if err := rw.MsgReadWriter.WriteMsg(msg); err != nil {
		return &writeError{err}
	}
	return nil
}

// maxEndedSessions bounds the sessions waiting for their drop event. The p2p
// server reports every drop right after the protocol returns, so the set only
// grows if those events stop being read.
const maxEndedSessions = 10_000

// discReasons holds the devp2p disconnect reason strings. Once a peer's
// protocols are running, the p2p server reports one of these as the drop reason
// when the peer sent it, or when the server itself disconnects the peer, which
// only happens while the sensor is stopping (see Conns.BeginShutdown). A code
// with no name is reported as unknownDiscReason followed by the code.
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
// the reason is its own error, and that error isn't a failed write: a handler
// that fails because the peer or the network already broke the connection
// returns an error too, but it is then a write error or the reason is the
// peer's disconnect.
//
// The drop event carries the reason only as text. The one overlap left is a
// sensor error that is itself a disconnect reason (the status exchange timing
// out returns "read timeout"): if the peer sent that same reason at the same
// moment, the session is credited to the sensor.
func disconnectInitiator(protocolErr error, reason string) string {
	var werr *writeError
	if protocolErr != nil && !errors.Is(protocolErr, io.EOF) && !errors.As(protocolErr, &werr) &&
		reason == protocolErr.Error() {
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

func (e *endedSessions) len() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.count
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
		// The last window can end after end, when a flush took a window
		// between reading the time and taking it; the session ends no earlier.
		end = window.End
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

// SessionReasonSensorStopped is the reason recorded for sessions the sensor
// ended by shutting down.
const SessionReasonSensorStopped = "sensor stopped"

// SessionReasonNoDropEvent is the reason recorded for a session that ended
// before shutdown but whose drop event never arrived, when its own error says
// nothing either.
const SessionReasonNoDropEvent = "no drop event"

// PeerDropped completes the oldest ended session for a peer with the reason
// the p2p server gave when it dropped the peer (PeerEvent.Error), and returns
// it for writing. It returns false for peers that never ran the eth protocol,
// or when sessions aren't being recorded. Once shutdown has begun, a "client
// quitting" drop is the sensor's own disconnect.
func (c *Conns) PeerDropped(id enode.ID, reason string) (database.PeerSession, bool) {
	ended, ok := c.ended.take(id.String())
	if !ok {
		return database.PeerSession{}, false
	}
	defer c.notifyShutdown()
	session := ended.session
	if c.stopping.Load() && reason == ethp2p.DiscQuitting.Error() {
		session.Initiator = database.SessionInitiatorSensor
		session.Reason = SessionReasonSensorStopped
		return session, true
	}
	session.Reason = reason
	session.Initiator = disconnectInitiator(ended.protocolErr, reason)
	return session, true
}

// BeginShutdown marks the start of shutdown: from here on, peers the p2p server
// disconnects with "client quitting" are recorded as ended by the sensor. Call
// it before disconnecting peers, and keep handling drop events until
// WaitForPeers returns.
func (c *Conns) BeginShutdown() {
	c.stoppingAt.Store(time.Now())
	c.stopping.Store(true)
}

// DisconnectAll disconnects every peer that completed the status exchange,
// telling it the sensor is quitting. The p2p server does the same when it
// stops, but only after closing discovery, which can hang.
func (c *Conns) DisconnectAll() {
	for _, cn := range c.snapshotPeers() {
		cn.peer.Disconnect(ethp2p.DiscQuitting)
	}
}

// peerFinished records that an eth protocol connection has finished.
func (c *Conns) peerFinished() {
	c.running.Add(-1)
	c.notifyShutdown()
}

// notifyShutdown wakes WaitForPeers to check again.
func (c *Conns) notifyShutdown() {
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

// WaitForPeers waits until every eth protocol connection has finished and every
// held session has had its drop event, or until timeout or ctx ends. It returns
// how many connections are still running and how many sessions are still held.
func (c *Conns) WaitForPeers(ctx context.Context, timeout time.Duration) (running int64, held int) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		running, held = c.running.Load(), c.ended.len()
		if running == 0 && held == 0 {
			return running, held
		}
		select {
		case <-c.changed:
		case <-timer.C:
			return running, held
		case <-ctx.Done():
			return running, held
		}
	}
}

// EndedSessions returns the sessions still waiting for a drop event. Call it
// once shutdown has finished waiting (see WaitForPeers). A session that ended
// after shutdown began is recorded as ended by the sensor stopping. One that
// ended earlier missed its drop event, which shouldn't happen; it is recorded
// from the protocol's own error.
func (c *Conns) EndedSessions() []database.PeerSession {
	stoppingAt, _ := c.stoppingAt.Load().(time.Time)
	ended := c.ended.drain()
	sessions := make([]database.PeerSession, 0, len(ended))
	for _, e := range ended {
		session := e.session
		switch {
		case c.stopping.Load() && !session.DisconnectedAt.Before(stoppingAt.Truncate(time.Millisecond)):
			session.Initiator = database.SessionInitiatorSensor
			session.Reason = SessionReasonSensorStopped
		case e.protocolErr != nil:
			session.Reason = e.protocolErr.Error()
			session.Initiator = disconnectInitiator(e.protocolErr, session.Reason)
		default:
			session.Reason = SessionReasonNoDropEvent
			session.Initiator = database.SessionInitiatorNetwork
		}
		sessions = append(sessions, session)
	}
	return sessions
}
