package occupancy

import (
	"sync"
	"testing"
)

func TestOnlyOneOwnerAndNoStaleRelease(t *testing.T) {
	var reg, other Registry
	var wg sync.WaitGroup
	winners := make(chan Lease, 64)
	for range cap(winners) {
		wg.Go(func() {
			if l, ok := reg.Acquire(7); ok {
				winners <- l
			}
		})
	}
	wg.Wait()
	if len(winners) != 1 {
		t.Fatalf("owners=%d", len(winners))
	}
	old := <-winners
	if !reg.Owns(7, old) || reg.Owns(8, old) || other.Owns(7, old) {
		t.Fatal("invalid lease identity")
	}
	old.Release()
	next, ok := reg.Acquire(7)
	old.Release()
	if !ok || !reg.Owns(7, next) || reg.Owns(7, old) {
		t.Fatal("stale release affected new owner")
	}
}
