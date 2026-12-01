package p2p

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	ethp2p "github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"

	"github.com/0xPolygon/polygon-cli/p2p/database"
)

func key(direction Direction, name string) database.PeerMessageKey {
	return database.PeerMessageKey{Direction: string(direction), Name: name}
}

// TestTrafficRWCountsEveryWireMessage checks that packets and payload bytes are
// counted in both directions, including codes the sensor has no handler for.
func TestConnRWCountsEveryWireMessage(t *testing.T) {
	local, remote := ethp2p.MsgPipe()
	t.Cleanup(func() {
		_ = local.Close()
		_ = remote.Close()
	})
	traffic := newRecordingPeerMessages(time.Now())
	rw := &connRW{MsgReadWriter: local, messages: traffic}

	go func() {
		_ = ethp2p.Send(remote, eth.GetBlockHeadersMsg, []uint64{1, 2})
		_ = ethp2p.Send(remote, 0x0b, []byte{1, 2, 3})
	}()
	for range 2 {
		msg, err := rw.ReadMsg()
		if err != nil {
			t.Fatal(err)
		}
		if err := msg.Discard(); err != nil {
			t.Fatal(err)
		}
	}

	go func() {
		for range 2 {
			msg, err := remote.ReadMsg()
			if err != nil {
				return
			}
			_ = msg.Discard()
		}
	}()
	for range 2 {
		if err := ethp2p.Send(rw, eth.BlockHeadersMsg, []byte{1, 2, 3, 4}); err != nil {
			t.Fatal(err)
		}
	}

	window, ok := traffic.take(time.Now().Add(time.Millisecond), false)
	if !ok {
		t.Fatal("no window")
	}
	counts := window.Counts
	want := map[database.PeerMessageKey]database.MessageCounts{
		key(MsgReceived, "GetBlockHeaders"): {Packets: 1, Bytes: 3},
		key(MsgReceived, "Unknown(0x0b)"):   {Packets: 1, Bytes: 4},
		key(MsgSent, "BlockHeaders"):        {Packets: 2, Bytes: 10},
	}
	if len(counts) != len(want) {
		t.Fatalf("counts = %v, want %v", counts, want)
	}
	for k, w := range want {
		if counts[k] != w {
			t.Errorf("%v = %+v, want %+v", k, counts[k], w)
		}
	}
}

// TestPeerTrafficWindowsAreContiguous checks that each take returns the counts
// since the previous one and starts the next window where it ended.
func TestPeerTrafficWindowsAreContiguous(t *testing.T) {
	t0 := time.Unix(1_000, 0)
	traffic := newRecordingPeerMessages(t0)
	traffic.IncrementReceived("NewPooledTransactionHashes", 5)
	traffic.addPacket(MsgReceived, eth.NewPooledTransactionHashesMsg, 200)
	traffic.IncrementReceived("NewPooledTransactionHashes", 2)

	t1 := t0.Add(time.Minute)
	first, ok := traffic.take(t1, false)
	if !ok || !first.Start.Equal(t0) || !first.End.Equal(t1) {
		t.Fatalf("first window = %v..%v, want %v..%v", first.Start, first.End, t0, t1)
	}
	got := first.Counts[key(MsgReceived, "NewPooledTransactionHashes")]
	if got != (database.MessageCounts{Messages: 7, Packets: 1, Bytes: 200}) {
		t.Fatalf("counts = %+v", got)
	}

	t2 := t1.Add(time.Minute)
	second, ok := traffic.take(t2, false)
	if !ok || !second.Start.Equal(t1) || !second.End.Equal(t2) || len(second.Counts) != 0 {
		t.Fatalf("second window = %v..%v with %v, want an empty %v..%v", second.Start, second.End, second.Counts, t1, t2)
	}
}

// TestPeerTrafficWindowsNeverShareAStart checks the takes that would write a
// window ending before it starts, or starting in the same millisecond as the
// previous one: a flush racing a new connection waits for the next flush, a
// final take always returns the remainder, and nothing is taken after it.
func TestPeerTrafficWindowsNeverShareAStart(t *testing.T) {
	t0 := time.Unix(1_000, 0)
	traffic := newRecordingPeerMessages(t0.Add(300 * time.Microsecond))
	traffic.IncrementReceived("Transactions", 1)

	if _, ok := traffic.take(t0.Add(900*time.Microsecond), false); ok {
		t.Fatal("took a window shorter than a millisecond")
	}
	if _, ok := traffic.take(t0.Add(-time.Second), false); ok {
		t.Fatal("took a window ending before it started")
	}

	t1 := t0.Add(1500 * time.Microsecond)
	first, ok := traffic.take(t1, false)
	if !ok || !first.Start.Equal(t0) || !first.End.Equal(t0.Add(time.Millisecond)) || len(first.Counts) != 1 {
		t.Fatalf("first window = %+v, %v", first, ok)
	}

	traffic.IncrementReceived("Transactions", 1)
	last, ok := traffic.take(t1.Add(-time.Second), true)
	if !ok || !last.Start.Equal(first.End) || !last.End.Equal(first.End) || len(last.Counts) != 1 {
		t.Fatalf("final window = %+v, %v", last, ok)
	}
	if _, ok := traffic.take(t1.Add(time.Minute), false); ok {
		t.Fatal("took a window after the final one")
	}

	if _, ok := NewPeerMessages().take(t1, true); ok {
		t.Fatal("a counter not recording traffic returned a window")
	}
}

// TestDisconnectInitiator checks who is credited with ending a session.
func TestDisconnectInitiator(t *testing.T) {
	cases := []struct {
		name        string
		protocolErr error
		reason      string
		want        string
	}{
		{"handler error", errors.New("invalid status"), "invalid status", database.SessionInitiatorSensor},
		{"status timeout", ethp2p.DiscReadTimeout, "read timeout", database.SessionInitiatorSensor},
		{"peer disconnect", io.EOF, ethp2p.DiscTooManyPeers.Error(), database.SessionInitiatorPeer},
		{"peer useless", io.EOF, ethp2p.DiscUselessPeer.Error(), database.SessionInitiatorPeer},
		{"write after the peer left", ethp2p.ErrShuttingDown, ethp2p.DiscTooManyPeers.Error(), database.SessionInitiatorPeer},
		{"write after the network failed", errors.New("write tcp: broken pipe"), "read tcp: connection reset by peer", database.SessionInitiatorNetwork},
		{"connection closed", io.EOF, "EOF", database.SessionInitiatorNetwork},
		{"connection reset", io.EOF, "read tcp 1.2.3.4:30303: connection reset by peer", database.SessionInitiatorNetwork},
		{"unnamed disconnect code", io.EOF, ethp2p.DiscReason(0x20).Error(), database.SessionInitiatorPeer},
		{"malformed disconnect", io.EOF, ethp2p.DiscReason(ethp2p.DiscInvalid).Error(), database.SessionInitiatorPeer},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := disconnectInitiator(tc.protocolErr, tc.reason); got != tc.want {
				t.Fatalf("initiator = %q, want %q", got, tc.want)
			}
		})
	}
}

// trafficDB records peer message windows and accepts peer sessions.
type trafficDB struct {
	database.Database
	windows []database.PeerMessageWindow
}

func (r *trafficDB) ShouldWritePeerMessages() bool { return true }
func (r *trafficDB) ShouldWritePeerSessions() bool { return true }
func (r *trafficDB) WritePeerMessages(_ context.Context, _ *enode.Node, w database.PeerMessageWindow) {
	r.windows = append(r.windows, w)
}

func testNode(t *testing.T) *enode.Node {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return enode.NewV4(&key.PublicKey, nil, 0, 0)
}

// TestFinishWritesLastWindowAndCompletesSessionOnDrop checks that a closing
// connection writes its remaining traffic and that its session is written with
// the drop reason once the p2p server reports it, oldest session first, and
// that a connection that failed the status exchange records nothing.
func TestFinishWritesLastWindowAndCompletesSessionOnDrop(t *testing.T) {
	db := &trafficDB{Database: database.NoDatabase()}
	conns := &Conns{conns: make(map[string]*conn), ended: newEndedSessions()}
	node := testNode(t)
	connectedAt := time.Unix(2_000, 0)

	newConn := func() *conn {
		c := &conn{
			node:        node,
			db:          db,
			conns:       conns,
			peer:        ethp2p.NewPeer(node.ID(), "bor/v2.0.0", nil),
			peerURL:     node.URLv4(),
			version:     69,
			connectedAt: connectedAt,
			messages:    newRecordingPeerMessages(connectedAt),
			statusDone:  true,
		}
		c.messages.addPacket(MsgReceived, eth.StatusMsg, 10)
		return c
	}

	failedStatus := newConn()
	failedStatus.statusDone = false
	failedStatus.finish(context.Background(), errors.New("network ID mismatch"))
	newConn().finish(context.Background(), io.EOF)
	newConn().finish(context.Background(), errors.New("bad block"))

	if len(db.windows) != 2 || db.windows[0].Counts[key(MsgReceived, "Status")].Packets != 1 {
		t.Fatalf("windows = %+v, want one per connection with the status packet", db.windows)
	}

	first, ok := conns.PeerDropped(node.ID(), ethp2p.DiscTooManyPeers.Error())
	if !ok {
		t.Fatal("first session not found")
	}
	if first.Initiator != database.SessionInitiatorPeer || first.Reason != "too many peers" ||
		first.Name != "bor/v2.0.0" || first.EthVersion != 69 || !first.ConnectedAt.Equal(connectedAt) {
		t.Fatalf("first session = %+v", first)
	}
	second, ok := conns.PeerDropped(node.ID(), "bad block")
	if !ok || second.Initiator != database.SessionInitiatorSensor {
		t.Fatalf("second session = %+v, %v", second, ok)
	}
	if _, ok := conns.PeerDropped(node.ID(), "EOF"); ok {
		t.Fatal("a drop with no ended session returned one")
	}
}

// TestCountMsgFeedsTraffic checks that handler item counts land on the same key
// as the wire counts for that message.
func TestCountMsgFeedsTraffic(t *testing.T) {
	c := newTestConn(&recordRW{}, sharedTestConns(t, false))
	c.countMsgReceived("NewBlockHashes", 3)
	c.messages.addPacket(MsgReceived, eth.NewBlockHashesMsg, 99)
	window, _ := c.messages.take(time.Now().Add(time.Millisecond), false)
	got := window.Counts[key(MsgReceived, "NewBlockHashes")]
	if got != (database.MessageCounts{Messages: 3, Packets: 1, Bytes: 99}) {
		t.Fatalf("counts = %+v", got)
	}
}

// TestEndedSessionsAtShutdown checks the sessions still waiting for a drop
// event when shutdown finishes: those that ended after shutdown began are
// returned as ended by the sensor stopping, earlier ones from their own error,
// and each only once.
func TestEndedSessionsAtShutdown(t *testing.T) {
	conns := &Conns{ended: newEndedSessions()}
	node := testNode(t)
	before := time.Now().Add(-time.Minute)
	conns.ended.add(database.PeerSession{NodeID: testNode(t).ID().String(), DisconnectedAt: before}, errors.New("bad block"))
	conns.ended.add(database.PeerSession{NodeID: testNode(t).ID().String(), DisconnectedAt: before}, nil)
	conns.BeginShutdown()
	conns.ended.add(database.PeerSession{NodeID: node.ID().String(), DisconnectedAt: time.Now()}, io.EOF)
	conns.ended.add(database.PeerSession{NodeID: testNode(t).ID().String(), DisconnectedAt: time.Now()}, io.EOF)
	conns.ended.add(database.PeerSession{NodeID: testNode(t).ID().String(), DisconnectedAt: time.Now()}, errors.New("bad header"))

	got := map[string]int{}
	for _, s := range conns.EndedSessions() {
		got[s.Initiator+"/"+s.Reason]++
	}
	want := map[string]int{
		database.SessionInitiatorSensor + "/" + SessionReasonSensorStopped: 2,
		database.SessionInitiatorSensor + "/bad block":                     1,
		database.SessionInitiatorSensor + "/bad header":                    1,
		database.SessionInitiatorNetwork + "/" + SessionReasonNoDropEvent:  1,
	}
	if len(got) != len(want) {
		t.Fatalf("sessions = %v, want %v", got, want)
	}
	for k, n := range want {
		if got[k] != n {
			t.Fatalf("sessions = %v, want %v", got, want)
		}
	}
	if len(conns.EndedSessions()) != 0 {
		t.Fatal("sessions returned twice")
	}
	if _, ok := conns.PeerDropped(node.ID(), "EOF"); ok {
		t.Fatal("a drained session was returned again on drop")
	}
}

// TestPeerDroppedDuringShutdown checks that once shutdown has begun the
// sensor's own "client quitting" disconnect is recorded as the sensor stopping,
// while a peer that leaves for its own reason keeps it, and that before
// shutdown "client quitting" is the peer's.
func TestPeerDroppedDuringShutdown(t *testing.T) {
	conns := &Conns{ended: newEndedSessions()}
	a, b, c := testNode(t), testNode(t), testNode(t)
	quitting := ethp2p.DiscQuitting.Error()

	conns.ended.add(database.PeerSession{NodeID: a.ID().String()}, io.EOF)
	if s, _ := conns.PeerDropped(a.ID(), quitting); s.Initiator != database.SessionInitiatorPeer || s.Reason != quitting {
		t.Fatalf("before shutdown: %+v", s)
	}

	conns.BeginShutdown()
	conns.ended.add(database.PeerSession{NodeID: b.ID().String()}, io.EOF)
	conns.ended.add(database.PeerSession{NodeID: c.ID().String()}, io.EOF)
	if s, _ := conns.PeerDropped(b.ID(), quitting); s.Initiator != database.SessionInitiatorSensor || s.Reason != SessionReasonSensorStopped {
		t.Fatalf("sensor's disconnect: %+v", s)
	}
	tooMany := ethp2p.DiscTooManyPeers.Error()
	if s, _ := conns.PeerDropped(c.ID(), tooMany); s.Initiator != database.SessionInitiatorPeer || s.Reason != tooMany {
		t.Fatalf("peer leaving during shutdown: %+v", s)
	}
}

// TestFinishSessionEndsWithLastWindow checks that a session never ends before
// its last traffic window, even when a flush took a window after finish read
// the time.
func TestFinishSessionEndsWithLastWindow(t *testing.T) {
	db := &trafficDB{Database: database.NoDatabase()}
	conns := &Conns{conns: make(map[string]*conn), ended: newEndedSessions()}
	node := testNode(t)
	traffic := newRecordingPeerMessages(time.Now())
	c := &conn{
		node:        node,
		db:          db,
		conns:       conns,
		peer:        ethp2p.NewPeer(node.ID(), "x", nil),
		connectedAt: time.Now(),
		messages:    traffic,
		statusDone:  true,
	}
	later := time.Now().Add(time.Second)
	if _, ok := traffic.take(later, false); !ok {
		t.Fatal("flush took no window")
	}
	c.finish(context.Background(), io.EOF)
	session, ok := conns.PeerDropped(node.ID(), "EOF")
	if !ok || len(db.windows) != 1 {
		t.Fatalf("session %v, windows %v", ok, db.windows)
	}
	if session.DisconnectedAt.Before(db.windows[0].End) {
		t.Fatalf("session ends %v, before its last window ends %v", session.DisconnectedAt, db.windows[0].End)
	}
}

// TestWriteErrorIsNeverTheSensors checks that a handler returning a failed
// write, which the p2p server also reports as the drop reason, is credited to
// the network rather than the sensor.
func TestWriteErrorIsNeverTheSensors(t *testing.T) {
	local, remote := ethp2p.MsgPipe()
	_ = remote.Close()
	t.Cleanup(func() { _ = local.Close() })
	rw := &connRW{MsgReadWriter: local}
	err := ethp2p.Send(rw, eth.BlockHeadersMsg, []byte{1})
	var werr *writeError
	if !errors.As(err, &werr) {
		t.Fatalf("write error = %v, want a writeError", err)
	}
	if got := disconnectInitiator(err, err.Error()); got != database.SessionInitiatorNetwork {
		t.Fatalf("initiator = %q, want network", got)
	}
}

// TestPeerTrafficConcurrentCountsAreKept checks that counts made while windows
// are being taken all land in some window.
func TestPeerTrafficConcurrentCountsAreKept(t *testing.T) {
	traffic := newRecordingPeerMessages(time.Unix(1_000, 0))
	const writers, each = 8, 2_000
	var wg sync.WaitGroup
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range each {
				traffic.addPacket(MsgReceived, eth.TransactionsMsg, 3)
				traffic.IncrementReceived("Transactions", 2)
				traffic.addPacket(MsgSent, 0x40, 1)
			}
		}()
	}
	var total, other database.MessageCounts
	end := time.Unix(1_000, 0)
	collect := func(final bool) {
		end = end.Add(time.Millisecond)
		w, ok := traffic.take(end, final)
		if !ok {
			return
		}
		tx := w.Counts[key(MsgReceived, "Transactions")]
		total.Messages += tx.Messages
		total.Packets += tx.Packets
		total.Bytes += tx.Bytes
		other.Packets += w.Counts[key(MsgSent, "Unknown(0x40)")].Packets
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
			collect(false)
		}
	}
	collect(true)
	n := uint64(writers * each)
	if total != (database.MessageCounts{Messages: 2 * n, Packets: n, Bytes: 3 * n}) || other.Packets != n {
		t.Fatalf("totals = %+v, other packets = %d, want %d of each", total, other.Packets, n)
	}
}

// TestNoTrafficWhenPeerMessagesOff checks that a connection without a traffic
// counter (peer messages off) still counts messages for metrics and writes no
// window when it ends.
func TestNoTrafficWhenPeerMessagesOff(t *testing.T) {
	c := newTestConn(&recordRW{}, sharedTestConns(t, false))
	c.messages = NewPeerMessages()
	c.statusDone = true
	c.countMsgReceived("NewBlockHashes", 1)
	c.countMsgSent("GetBlockHeaders", 1)
	db := &trafficDB{Database: database.NoDatabase()}
	c.db = db
	c.node = testNode(t)
	c.peer = ethp2p.NewPeer(c.node.ID(), "x", nil)
	c.conns = &Conns{ended: newEndedSessions()}
	c.finish(context.Background(), io.EOF)
	if len(db.windows) != 0 {
		t.Fatalf("windows = %v, want none", db.windows)
	}
}

// TestWaitForPeers checks that shutdown waits for running connections and held
// sessions, and reports what is left when its context ends.
func TestWaitForPeers(t *testing.T) {
	conns := &Conns{ended: newEndedSessions(), changed: make(chan struct{}, 1)}
	node := testNode(t)
	conns.running.Add(2)
	conns.ended.add(database.PeerSession{NodeID: node.ID().String()}, io.EOF)
	go func() {
		time.Sleep(20 * time.Millisecond)
		conns.peerFinished()
		conns.PeerDropped(node.ID(), "EOF")
	}()
	// One connection never finishes, so the first wait runs until its deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if running, held := conns.WaitForPeers(ctx); running != 1 || held != 0 {
		t.Fatalf("left = %d running, %d held, want 1, 0", running, held)
	}

	go conns.peerFinished()
	if running, held := conns.WaitForPeers(context.Background()); running != 0 || held != 0 {
		t.Fatalf("left = %d running, %d held, want none", running, held)
	}
}

// TestPeerMessagesFeedsAPIAndWindows checks that one set of counters serves
// the API snapshot (cumulative items and handler calls) and the database
// windows (items, packets and bytes since the previous take).
func TestPeerMessagesFeedsAPIAndWindows(t *testing.T) {
	t0 := time.Unix(1_000, 0)
	pm := newRecordingPeerMessages(t0)
	pm.IncrementReceived("PooledTransactions", 4)
	pm.IncrementReceived("Transactions", 3)
	pm.IncrementSent("GetBlockHeaders", 1)
	pm.addPacket(MsgReceived, eth.PooledTransactionsMsg, 100)

	first, _ := pm.take(t0.Add(time.Minute), false)
	pm.IncrementReceived("Transactions", 2)
	second, _ := pm.take(t0.Add(2*time.Minute), false)

	if got := first.Counts[key(MsgReceived, "PooledTransactions")]; got != (database.MessageCounts{Messages: 4, Packets: 1, Bytes: 100}) {
		t.Fatalf("first window PooledTransactions = %+v", got)
	}
	if got := second.Counts[key(MsgReceived, "Transactions")]; got != (database.MessageCounts{Messages: 2}) || len(second.Counts) != 1 {
		t.Fatalf("second window = %+v", second.Counts)
	}

	api := pm.Load()
	if api.Received.Transactions != 9 || api.PacketsReceived.Transactions != 3 || api.Sent.BlockHeaderRequests != 1 {
		t.Fatalf("api = %+v", api)
	}
	if api := NewPeerMessages(); api.Load() != (PeerMessageCounts{}) {
		t.Fatal("a new counter is not empty")
	}
}

// TestEnqueueAfterCloseDoesNotPanic checks that a transaction submitted while
// the sensor shuts down is dropped instead of crashing it.
func TestEnqueueAfterCloseDoesNotPanic(t *testing.T) {
	conns := &Conns{txBroadcastCh: make(chan types.Transactions, 1)}
	conns.Close()
	conns.Close()
	conns.EnqueueTxBroadcast(types.Transactions{})
}
