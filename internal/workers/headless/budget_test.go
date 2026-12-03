package headless

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestHandshakeIsNeverChargedToSharedBudget(t *testing.T) {
	b := &outputBudget{limit: 100}
	b.used.Store(90) // concurrent stderr already near the limit
	var peak atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if v := b.used.Load(); v > peak.Load() {
					peak.Store(v)
				}
			}
		}
	}()
	first := true
	for range 10000 {
		first = true
		if charge(b, []byte(`{"type":"session"}`+"\n"), &first) {
			t.Fatal("exempt handshake tripped the budget")
		}
	}
	close(stop)
	wg.Wait()
	if peak.Load() > 90 || b.used.Load() != 90 {
		t.Fatalf("handshake was transiently charged: peak %d, used %d", peak.Load(), b.used.Load())
	}
	if !charge(b, make([]byte, 20), &first) || b.used.Load() != 110 {
		t.Fatal("later lines must be charged")
	}
	oversize := make([]byte, handshakeMax+1)
	first = true
	if !charge(&outputBudget{limit: 100}, oversize, &first) {
		t.Fatal("oversize first line is not exempt")
	}
}
