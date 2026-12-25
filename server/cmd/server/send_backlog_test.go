package main

import (
	"sync"
	"testing"
)

func TestRecordSendBacklogKeepsMax(t *testing.T) {
	sendBacklogMax.Store(0)
	t.Cleanup(func() { sendBacklogMax.Store(0) })

	for _, n := range []int64{3, 20, 7, 20, 1} {
		recordSendBacklog(n)
	}
	if got := sendBacklogMax.Load(); got != 20 {
		t.Fatalf("依次记录 3,20,7,20,1 后最大值 = %d，期望 20", got)
	}
}

// 很多 G 同时记录，最大值不能丢。G i 依次记录 i, i+workers, i+2·workers…，各 G 的值互相穿插，
// 所有 G 等同一个信号一起开始，Load 与 CompareAndSwap 之间常被别的 G 插进来。
func TestRecordSendBacklogConcurrent(t *testing.T) {
	t.Cleanup(func() { sendBacklogMax.Store(0) })

	const rounds, workers, steps = 20, 32, 2000
	const want = int64(workers * steps)
	for r := 0; r < rounds; r++ {
		sendBacklogMax.Store(0)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := int64(1); i <= workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for k := int64(0); k < steps; k++ {
					recordSendBacklog(k*workers + i)
				}
			}()
		}
		close(start)
		wg.Wait()
		if got := sendBacklogMax.Load(); got != want {
			t.Fatalf("第 %d 轮：最大值 = %d，期望 %d", r, got, want)
		}
	}
}
