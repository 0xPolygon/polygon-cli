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

// messageCounters are one message's cumulative counts in one direction: items
// and handler calls as the handlers count them, and wire packets and payload
// bytes as connRW counts them.
type messageCounters struct {
	messages, calls, packets, bytes atomic.Uint64
}

func (c *messageCounters) load() database.MessageCounts {
	return database.MessageCounts{
		Messages: c.messages.Load(),
		Packets:  c.packets.Load(),
		Bytes:    c.bytes.Load(),
	}
}

// PeerMessages counts one peer connection's messages. A single set of
// cumulative, lock-free counters per direction and message code serves both
// views: Load snapshots them for the API, and take diffs them against the
// previous take for the database's traffic windows.
type PeerMessages struct {
	counts [len(directions)][countedCodes]messageCounters

	mu sync.Mutex
	// other holds cumulative counts for names and codes without a counter
	// above. Only recorded with a window: the API has no field for them.
	other map[database.PeerMessageKey]database.MessageCounts
	// window is nil unless traffic is being written to the database.
	window *trafficWindow
}

// trafficWindow is the state of the database's traffic windows for one
// connection, guarded by PeerMessages.mu. Each take returns the counts since
// the previous take and starts a new window, so consecutive windows never
// overlap and a final take on disconnect covers exactly the remainder.
//
// Window bounds are kept at millisecond precision, the precision they are
// stored at, and a connection's windows never start in the same millisecond.
type trafficWindow struct {
	start     time.Time
	done      bool
	prev      [len(directions)][countedCodes]database.MessageCounts
	prevOther map[database.PeerMessageKey]database.MessageCounts
}

// NewPeerMessages creates a PeerMessages that counts for the API only.
func NewPeerMessages() *PeerMessages {
	return &PeerMessages{}
}

// newRecordingPeerMessages creates a PeerMessages that also counts wire
// packets and bytes and keeps traffic windows for the database, the first
// starting at start.
func newRecordingPeerMessages(start time.Time) *PeerMessages {
	return &PeerMessages{
		other: make(map[database.PeerMessageKey]database.MessageCounts),
		window: &trafficWindow{
			start:     start.Truncate(time.Millisecond),
			prevOther: make(map[database.PeerMessageKey]database.MessageCounts),
		},
	}
}

func (pm *PeerMessages) addOther(key database.PeerMessageKey, add database.MessageCounts) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	counts := pm.other[key]
	counts.Messages += add.Messages
	counts.Packets += add.Packets
	counts.Bytes += add.Bytes
	pm.other[key] = counts
}

func (pm *PeerMessages) increment(direction Direction, name string, count int64) {
	if code, ok := ethMessageCodes[name]; ok && code < countedCodes {
		c := &pm.counts[directionIndex(direction)][code]
		c.messages.Add(uint64(count))
		c.calls.Add(1)
		return
	}
	if pm.window != nil {
		pm.addOther(database.PeerMessageKey{Direction: string(direction), Name: name},
			database.MessageCounts{Messages: uint64(count)})
	}
}

// IncrementReceived records a received message carrying count items.
func (pm *PeerMessages) IncrementReceived(name string, count int64) {
	pm.increment(MsgReceived, name, count)
}

// IncrementSent records a sent message carrying count items.
func (pm *PeerMessages) IncrementSent(name string, count int64) {
	pm.increment(MsgSent, name, count)
}

// addPacket records one wire message and its payload size. Only counted when
// traffic is being written; nil-safe.
func (pm *PeerMessages) addPacket(direction Direction, code uint64, size uint32) {
	if pm == nil || pm.window == nil {
		return
	}
	if code < countedCodes {
		c := &pm.counts[directionIndex(direction)][code]
		c.packets.Add(1)
		c.bytes.Add(uint64(size))
		return
	}
	pm.addOther(database.PeerMessageKey{Direction: string(direction), Name: ethMessageName(code)},
		database.MessageCounts{Packets: 1, Bytes: uint64(size)})
}

// Load returns a snapshot of the counts for the API.
func (pm *PeerMessages) Load() PeerMessageCounts {
	var out PeerMessageCounts
	items := [len(directions)]*MessageCount{&out.Received, &out.Sent}
	calls := [len(directions)]*MessageCount{&out.PacketsReceived, &out.PacketsSent}
	for i := range directions {
		for code, name := range ethMessageNames {
			c := &pm.counts[i][code]
			items[i].IncrementByName(name, int64(c.messages.Load()))
			calls[i].IncrementByName(name, int64(c.calls.Load()))
		}
	}
	return out
}

// take returns the counts since the previous take, ending the window at end.
// It returns false, leaving the counts for the next take, when the window would
// not end at least a millisecond after it started, which happens when a flush
// races a connection that has just started. The final take, made once the
// connection has ended, always returns the remainder; later takes return false.
// Nothing is taken when traffic isn't being written.
//
// Counting doesn't stop for a take, which reads each counter once: a message
// counted while a take is running lands in that window or the next, and is
// never lost; its packet and its bytes may be split across the two.
func (pm *PeerMessages) take(end time.Time, final bool) (database.PeerMessageWindow, bool) {
	if pm == nil || pm.window == nil {
		return database.PeerMessageWindow{}, false
	}
	pm.mu.Lock()
	defer pm.mu.Unlock()
	w := pm.window
	if w.done {
		return database.PeerMessageWindow{}, false
	}
	end = end.Truncate(time.Millisecond)
	if !end.After(w.start) {
		if !final {
			return database.PeerMessageWindow{}, false
		}
		end = w.start
	}

	counts := make(map[database.PeerMessageKey]database.MessageCounts)
	add := func(key database.PeerMessageKey, cur database.MessageCounts, prev *database.MessageCounts) {
		delta := database.MessageCounts{
			Messages: cur.Messages - prev.Messages,
			Packets:  cur.Packets - prev.Packets,
			Bytes:    cur.Bytes - prev.Bytes,
		}
		*prev = cur
		if delta == (database.MessageCounts{}) {
			return
		}
		sum := counts[key]
		sum.Messages += delta.Messages
		sum.Packets += delta.Packets
		sum.Bytes += delta.Bytes
		counts[key] = sum
	}
	for i, direction := range directions {
		for code := range pm.counts[i] {
			key := database.PeerMessageKey{Direction: string(direction), Name: ethMessageName(uint64(code))}
			add(key, pm.counts[i][code].load(), &w.prev[i][code])
		}
	}
	for key, cur := range pm.other {
		prev := w.prevOther[key]
		add(key, cur, &prev)
		w.prevOther[key] = prev
	}

	window := database.PeerMessageWindow{Start: w.start, End: end, Counts: counts}
	w.start = end
	w.done = final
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
// and counts every wire message read from or written to the peer, including
// the status handshake and message codes the sensor doesn't handle, when
// traffic is being written. Sent messages are counted when the write is
// attempted, like the handlers' item counts, so a row's messages and packets
// agree even if the connection fails mid-write.
type connRW struct {
	ethp2p.MsgReadWriter
	messages *PeerMessages
}

func (rw *connRW) ReadMsg() (ethp2p.Msg, error) {
	msg, err := rw.MsgReadWriter.ReadMsg()
	if err == nil {
		rw.messages.addPacket(MsgReceived, msg.Code, msg.Size)
	}
	return msg, err
}

func (rw *connRW) WriteMsg(msg ethp2p.Msg) error {
	rw.messages.addPacket(MsgSent, msg.Code, msg.Size)
	if err := rw.MsgReadWriter.WriteMsg(msg); err != nil {
		return &writeError{err}
	}
	return nil
}

// maxEndedSessions bounds the sessions waiting for their drop event. The p2p
// server reports every drop right after the protocol returns, so the set only
// grows if those events stop being read.
const maxEndedSessions = 10_000

// discReasons holds the devp2p disconnect reason strings: the named codes, and
// DiscInvalid, which is what a malformed disconnect message decodes to. Once a
// peer's protocols are running, the p2p server reports one of these as the drop
// reason when the peer sent it, or when the server itself disconnects the peer,
// which only happens while the sensor is stopping (see Conns.BeginShutdown). A
// code with no name is reported as unknownDiscReason followed by the code.
var discReasons = func() map[string]struct{} {
	reasons := map[string]struct{}{ethp2p.DiscReason(ethp2p.DiscInvalid).Error(): {}}
	for r := ethp2p.DiscReason(0); r <= ethp2p.DiscSubprotocolError; r++ {
		reasons[r.Error()] = struct{}{}
	}
	return reasons
}()

const unknownDiscReason = "unknown disconnect reason "

// isSensorError reports whether a protocol error is the sensor rejecting the
// peer: not the connection closing (EOF) and not a failed write.
func isSensorError(protocolErr error) bool {
	var werr *writeError
	return protocolErr != nil && !errors.Is(protocolErr, io.EOF) && !errors.As(protocolErr, &werr)
}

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
	if isSensorError(protocolErr) && reason == protocolErr.Error() {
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
	if window, ok := c.messages.take(end, true); ok {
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
		if window, ok := cn.messages.take(now, false); ok {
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

// stoppingSince returns when shutdown began, or false before it has.
func (c *Conns) stoppingSince() (time.Time, bool) {
	if t := c.stoppingAt.Load(); t != nil {
		return *t, true
	}
	return time.Time{}, false
}

// PeerDropped completes the oldest ended session for a peer with the reason
// the p2p server gave when it dropped the peer (PeerEvent.Error), and returns
// it for writing. It returns false for peers that never ran the eth protocol,
// or when sessions aren't being recorded.
//
// Once shutdown has begun, a "client quitting" drop is taken to be the
// sensor's own disconnect. The drop event carries only the reason's text, so a
// peer that itself sends "client quitting" in that moment is recorded as the
// sensor stopping too.
func (c *Conns) PeerDropped(id enode.ID, reason string) (database.PeerSession, bool) {
	ended, ok := c.ended.take(id.String())
	if !ok {
		return database.PeerSession{}, false
	}
	defer c.notifyShutdown()
	session := ended.session
	if _, stopping := c.stoppingSince(); stopping && reason == ethp2p.DiscQuitting.Error() {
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
	now := time.Now()
	c.stoppingAt.Store(&now)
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
// held session has had its drop event, or until ctx ends. It returns how many
// connections are still running and how many sessions are still held.
func (c *Conns) WaitForPeers(ctx context.Context) (running int64, held int) {
	for {
		running, held = c.running.Load(), c.ended.len()
		if running == 0 && held == 0 {
			return running, held
		}
		select {
		case <-c.changed:
		case <-ctx.Done():
			return running, held
		}
	}
}

// EndedSessions returns the sessions still waiting for a drop event. Call it
// once shutdown has finished waiting (see WaitForPeers). A session the sensor
// ended by rejecting the peer keeps that error. Otherwise, one that ended
// after shutdown began is recorded as the sensor stopping; one that ended
// earlier missed its drop event, which shouldn't happen, and is recorded from
// its own error or as SessionReasonNoDropEvent.
func (c *Conns) EndedSessions() []database.PeerSession {
	stoppingAt, stopping := c.stoppingSince()
	ended := c.ended.drain()
	sessions := make([]database.PeerSession, 0, len(ended))
	for _, e := range ended {
		session := e.session
		switch {
		case isSensorError(e.protocolErr):
			session.Reason = e.protocolErr.Error()
			session.Initiator = database.SessionInitiatorSensor
		case stopping && !session.DisconnectedAt.Before(stoppingAt.Truncate(time.Millisecond)):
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
