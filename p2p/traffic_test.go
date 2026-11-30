package p2p

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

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
func TestTrafficRWCountsEveryWireMessage(t *testing.T) {
	local, remote := ethp2p.MsgPipe()
	t.Cleanup(func() {
		_ = local.Close()
		_ = remote.Close()
	})
	traffic := newPeerTraffic(time.Now())
	rw := &trafficRW{MsgReadWriter: local, traffic: traffic}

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
	traffic := newPeerTraffic(t0)
	traffic.addMessages(MsgReceived, "NewPooledTransactionHashes", 5)
	traffic.addPacket(MsgReceived, eth.NewPooledTransactionHashesMsg, 200)
	traffic.addMessages(MsgReceived, "NewPooledTransactionHashes", 2)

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
	traffic := newPeerTraffic(t0.Add(300 * time.Microsecond))
	traffic.addMessages(MsgReceived, "Transactions", 1)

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

	traffic.addMessages(MsgReceived, "Transactions", 1)
	last, ok := traffic.take(t1.Add(-time.Second), true)
	if !ok || !last.Start.Equal(first.End) || !last.End.Equal(first.End) || len(last.Counts) != 1 {
		t.Fatalf("final window = %+v, %v", last, ok)
	}
	if _, ok := traffic.take(t1.Add(time.Minute), false); ok {
		t.Fatal("took a window after the final one")
	}

	var off *peerTraffic
	if _, ok := off.take(t1, true); ok {
		t.Fatal("a nil traffic counter returned a window")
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
			messages:    &PeerMessages{window: newPeerTraffic(connectedAt)},
			statusDone:  true,
		}
		c.messages.window.addPacket(MsgReceived, eth.StatusMsg, 10)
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
	c.messages.window.addPacket(MsgReceived, eth.NewBlockHashesMsg, 99)
	window, _ := c.messages.window.take(time.Now().Add(time.Millisecond), false)
	got := window.Counts[key(MsgReceived, "NewBlockHashes")]
	if got != (database.MessageCounts{Messages: 3, Packets: 1, Bytes: 99}) {
		t.Fatalf("counts = %+v", got)
	}
}

// TestEndedSessionsAtShutdown checks that sessions still waiting for a drop
// event when the sensor stops are returned as ended by the sensor, once.
func TestEndedSessionsAtShutdown(t *testing.T) {
	conns := &Conns{ended: newEndedSessions()}
	node := testNode(t)
	conns.ended.add(database.PeerSession{NodeID: node.ID().String()}, io.EOF)
	conns.ended.add(database.PeerSession{NodeID: testNode(t).ID().String()}, io.EOF)

	sessions := conns.EndedSessions()
	if len(sessions) != 2 {
		t.Fatalf("sessions = %d, want 2", len(sessions))
	}
	for _, s := range sessions {
		if s.Initiator != database.SessionInitiatorSensor || s.Reason != SessionReasonSensorStopped {
			t.Fatalf("session = %+v", s)
		}
	}
	if len(conns.EndedSessions()) != 0 {
		t.Fatal("sessions returned twice")
	}
	if _, ok := conns.PeerDropped(node.ID(), "EOF"); ok {
		t.Fatal("a drained session was returned again on drop")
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

// TestWaitForPeers checks that shutdown waits for running connections and
// reports the ones still running when it gives up.
func TestWaitForPeers(t *testing.T) {
	conns := &Conns{}
	conns.running.Add(2)
	go func() {
		time.Sleep(20 * time.Millisecond)
		conns.running.Add(-1)
	}()
	// One connection never finishes, so the first wait runs to its timeout.
	if n := conns.WaitForPeers(200 * time.Millisecond); n != 1 {
		t.Fatalf("still running = %d, want 1", n)
	}
	conns.running.Add(-1)
	if n := conns.WaitForPeers(time.Second); n != 0 {
		t.Fatalf("still running = %d, want 0", n)
	}
}
