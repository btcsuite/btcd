package peer

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/btcsuite/btcd/wire/v2"
)

// TestOutputClaimReleasedOnce checks both completion paths while they
// race for the ownership claim shared by copies of one outbound message.
func TestOutputClaimReleasedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPeerBase(&Config{}, true)
		done := make(chan struct{}, 128)
		msg := outMsg{msg: wire.NewMsgPong(0), doneChan: done}
		if !p.reserveOutput(&msg) {
			t.Fatal("initial reservation failed")
		}
		var wg sync.WaitGroup
		for i := 0; i < 128; i++ {
			wg.Add(1)
			go func(async bool, copy outMsg) {
				defer wg.Done()
				if async {
					copy.signalDoneAsync()
				} else {
					copy.signalDone()
				}
			}(i%2 == 0, msg)
		}
		wg.Wait()
		synctest.Wait()
		<-done
		if count := atomic.LoadInt64(&p.pendingOutput); count != 0 {
			t.Fatalf("pending output after competing completions: %d, want 0", count)
		}
		if len(done) != 0 {
			t.Fatalf("received %d duplicate completion notifications", len(done))
		}
	})
}
