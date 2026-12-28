package peer

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// TestRecoverFromPanic verifies that recoverFromPanic catches a panic
// and disconnects the peer instead of crashing the process.
func TestRecoverFromPanic(t *testing.T) {
	t.Parallel()

	// Build a minimal Peer with a closed quit channel so
	// Disconnect() does not block or nil-deref.
	p := &Peer{
		quit: make(chan struct{}),
	}

	// Simulate a goroutine that panics.
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer p.recoverFromPanic()

		panic("test: crafted message decode")
	}()

	<-done

	// After recovery, the disconnect flag must be set.
	if atomic.LoadInt32(&p.disconnect) == 0 {
		t.Fatal("expected disconnect flag to be set " +
			"after panic recovery")
	}
}

// TestQueueMessageDisconnectRace verifies that queue operations preserve
// completion semantics while a peer is being torn down.
func TestQueueMessageDisconnectRace(t *testing.T) {
	p := newPeerBase(&Config{}, true)
	atomic.StoreInt32(&p.connected, 1)

	// This state models the exact control point where QueueMessage already
	// observed Connected(), then Disconnect closed quit before the send.
	close(p.quit)

	const messages = outputBufferSize * 3
	doneChans := make([]chan struct{}, 0, messages)
	queued := make(chan struct{})
	go func() {
		defer close(queued)
		for i := 0; i < messages; i++ {
			done := make(chan struct{}, 1)
			doneChans = append(doneChans, done)
			p.QueueMessage(wire.NewMsgPing(uint64(i)), done)
		}
	}()

	select {
	case <-queued:
	case <-time.After(time.Second):
		t.Fatal("queueing messages blocked after disconnect")
	}

	for i, done := range doneChans {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatalf("message %d did not receive completion", i)
		}
	}

	invQueued := make(chan struct{})
	go func() {
		defer close(invQueued)
		for i := 0; i < messages; i++ {
			hash := chainhash.Hash{byte(i)}
			p.QueueInventory(wire.NewInvVect(wire.InvTypeTx, &hash))
		}
	}()

	select {
	case <-invQueued:
	case <-time.After(time.Second):
		t.Fatal("queueing inventory blocked after disconnect")
	}
}

// TestOutMsgSignalDoneExactlyOnce verifies that competing queue owners converge
// on one completion notification.
func TestOutMsgSignalDoneExactlyOnce(t *testing.T) {
	done := make(chan struct{}, 2)
	msg := outMsg{
		doneChan: done,
		doneFlag: new(uint32),
	}

	const contenders = 100
	var wg sync.WaitGroup
	wg.Add(contenders)
	for i := 0; i < contenders; i++ {
		go func() {
			defer wg.Done()
			msg.signalDone()
		}()
	}
	wg.Wait()

	select {
	case <-done:
	default:
		t.Fatal("completion notification was not delivered")
	}
	select {
	case <-done:
		t.Fatal("completion notification was delivered more than once")
	default:
	}
}

// newQueueBudgetTestPeer returns a connected peer with only its queue handler
// running.
func newQueueBudgetTestPeer() *Peer {
	p := newPeerBase(&Config{TrickleInterval: time.Hour}, true)
	atomic.StoreInt32(&p.connected, 1)
	return p
}

// requireQueueDisconnect waits for a queue budget to disconnect the peer and
// for its handler to finish draining.
func requireQueueDisconnect(t *testing.T, p *Peer) {
	t.Helper()

	select {
	case <-p.quit:
	case <-time.After(5 * time.Second):
		t.Fatal("peer did not disconnect after reaching its queue budget")
	}

	select {
	case <-p.queueQuit:
	case <-time.After(5 * time.Second):
		t.Fatal("queue handler did not finish after disconnect")
	}
}

// TestQueueHandlerMessageBudget verifies that complete messages retained
// behind an active write stay within the queue budget.
func TestQueueHandlerMessageBudget(t *testing.T) {
	p := newQueueBudgetTestPeer()
	go p.queueHandler()

	headers := &wire.MsgHeaders{
		Headers: make([]*wire.BlockHeader, wire.MaxBlockHeadersPerMsg),
	}
	fits := int64(maxPendingBytes) / pendingSize(headers)

	for i := int64(0); i < fits; i++ {
		p.QueueMessage(headers, nil)
	}
	if got := atomic.LoadInt64(&p.pendingOutput); got != fits {
		t.Fatalf("pending messages: got %d, want %d", got, fits)
	}

	p.QueueMessage(headers, nil)
	p.QueueMessage(headers, nil)

	requireQueueDisconnect(t, p)
	select {
	case msg := <-p.sendQueue:
		msg.signalDone()
	default:
	}
	if got := atomic.LoadInt64(&p.pendingOutput); got != 0 {
		t.Fatalf("pending messages after cleanup: got %d, want 0", got)
	}
	if got := atomic.LoadInt64(&p.pendingBytes); got != 0 {
		t.Fatalf("pending bytes after cleanup: got %d, want 0", got)
	}
}

// TestSmallMessageBurst verifies that a peer which sends many small requests
// back to back is not disconnected while the replies wait to be written.
func TestSmallMessageBurst(t *testing.T) {
	p := newQueueBudgetTestPeer()
	go p.queueHandler()
	defer func() {
		p.Disconnect()
		<-p.queueQuit
	}()

	const burst = 20000
	for i := 0; i < burst; i++ {
		p.QueueMessage(wire.NewMsgPong(uint64(i)), nil)
	}
	if !p.Connected() {
		t.Fatalf("disconnected by %d queued pongs", burst)
	}
}

// TestOversizedMessage verifies that a message larger than the whole budget
// is still accepted when nothing else is waiting.
func TestOversizedMessage(t *testing.T) {
	p := newPeerBase(&Config{}, true)
	big := &wire.MsgCFilter{Data: make([]byte, maxPendingBytes+1)}

	first := outMsg{msg: big}
	if !p.reserveOutput(&first) {
		t.Fatal("lone oversized message refused")
	}
	second := outMsg{msg: wire.NewMsgPong(0)}
	if p.reserveOutput(&second) {
		t.Fatal("accepted a message past the budget")
	}
}

// TestQueueHandlerInventoryBudget verifies that trickled inventory has a
// finite number of retained batches.
func TestQueueHandlerInventoryBudget(t *testing.T) {
	p := newQueueBudgetTestPeer()
	p.flagsMtx.Lock()
	p.versionKnown = true
	p.flagsMtx.Unlock()
	go p.queueHandler()

	for i := 0; i <= maxPendingInventory; i++ {
		hash := chainhash.Hash{
			byte(i), byte(i >> 8), byte(i >> 16), byte(i >> 24),
		}
		p.outputInvChan <- wire.NewInvVect(wire.InvTypeTx, &hash)
	}

	requireQueueDisconnect(t, p)
}
