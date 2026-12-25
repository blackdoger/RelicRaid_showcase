package raid

import (
	"sync"
	"testing"
	"time"
)

// fakeElapsed 是可以手动拨动的"单调时钟经过时间"。测试 G 拨、生成器读，加锁防数据竞争。
type fakeElapsed struct {
	mu sync.Mutex
	d  time.Duration
}

func (f *fakeElapsed) get() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.d
}

func (f *fakeElapsed) set(d time.Duration) {
	f.mu.Lock()
	f.d = d
	f.mu.Unlock()
}

func testGen(baseMs int64) (*runIDGen, *fakeElapsed) {
	clock := &fakeElapsed{}
	return &runIDGen{machine: 3, baseMs: baseMs, elapsed: clock.get, lastMs: -1}, clock
}

func splitRunID(id int64) (ms, machine, seq int64) {
	return id >> (runIDMachineBits + runIDSeqBits), (id >> runIDSeqBits) & (1<<runIDMachineBits - 1), id & runIDMaxSeq
}

// 同一毫秒里序号依次加 1；进入新的一毫秒序号回到 0。机器号原样放在中间。
func TestRunIDSequenceWithinAndAcrossMilliseconds(t *testing.T) {
	g, clock := testGen(1000)
	for want := int64(0); want < 3; want++ {
		ms, machine, seq := splitRunID(g.Next())
		if ms != 1000 || machine != 3 || seq != want {
			t.Fatalf("id #%d in the same millisecond = (ms %d, machine %d, seq %d), want (1000, 3, %d)", want, ms, machine, seq, want)
		}
	}
	clock.set(5 * time.Millisecond)
	if ms, _, seq := splitRunID(g.Next()); ms != 1005 || seq != 0 {
		t.Errorf("first id in a new millisecond = (ms %d, seq %d), want (1005, 0)", ms, seq)
	}
}

// 一毫秒里的 4096 个序号用完后，必须等到下一毫秒再发，不能让序号溢出到机器号那几位、也不能重复。
func TestRunIDWaitsWhenSequenceExhausted(t *testing.T) {
	g, clock := testGen(1000)
	for i := 0; i <= runIDMaxSeq; i++ {
		g.Next()
	}
	got := make(chan int64, 1)
	go func() { got <- g.Next() }()
	select {
	case id := <-got:
		t.Fatalf("4097th id in the same millisecond returned %d immediately; it must wait for the next millisecond", id)
	case <-time.After(50 * time.Millisecond):
	}
	clock.set(time.Millisecond)
	select {
	case id := <-got:
		if ms, machine, seq := splitRunID(id); ms != 1001 || machine != 3 || seq != 0 {
			t.Errorf("id after the wait = (ms %d, machine %d, seq %d), want (1001, 3, 0)", ms, machine, seq)
		}
	case <-time.After(time.Second):
		t.Fatal("generator did not continue after the clock moved to the next millisecond")
	}
}

// 等下一毫秒期间时钟一下跳了好几毫秒（线程被抢占、机器卡顿）：时间戳要用重新读到的真实值，
// 不能自己在旧值上加一——那样记下的 lastMs 会落后真实时间，ID 里的时间也就不准了。
func TestRunIDWaitUsesActualTimeAfterJump(t *testing.T) {
	g, clock := testGen(1000)
	for i := 0; i <= runIDMaxSeq; i++ {
		g.Next()
	}
	got := make(chan int64, 1)
	go func() { got <- g.Next() }()
	time.Sleep(20 * time.Millisecond)
	clock.set(5 * time.Millisecond)
	select {
	case id := <-got:
		if ms, _, seq := splitRunID(id); ms != 1005 || seq != 0 {
			t.Errorf("id after a 5ms jump = (ms %d, seq %d), want (1005, 0): use the time actually read, not last+1", ms, seq)
		}
	case <-time.After(time.Second):
		t.Fatal("generator did not continue after the clock jumped")
	}
}

// 多个房间 G 同时开战：一万个 ID 两两不同，并且每个 G 自己拿到的序列严格递增。
func TestRunIDConcurrentUniqueAndIncreasing(t *testing.T) {
	g := newRunIDGen(0)
	const workers, each = 8, 1250
	results := make([][]int64, workers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				results[w] = append(results[w], g.Next())
			}
		}(w)
	}
	wg.Wait()
	seen := make(map[int64]bool, workers*each)
	for w, ids := range results {
		for i, id := range ids {
			if seen[id] {
				t.Fatalf("duplicate run_id %d", id)
			}
			seen[id] = true
			if i > 0 && id <= ids[i-1] {
				t.Fatalf("worker %d: id %d after %d, want strictly increasing", w, id, ids[i-1])
			}
		}
	}
}

// 真实生成器：锚点取墙上时间，所以时间戳是"从 2026-01-01 起的毫秒数"，而不是"进程启动后的毫秒数"——
// 后者重启后会从 0 重新数，和上一次运行的 ID 重复。
func TestRunIDAnchoredToWallClock(t *testing.T) {
	ms, _, _ := splitRunID(newRunIDGen(0).Next())
	want := time.Since(runIDEpoch).Milliseconds()
	if diff := want - ms; diff < 0 || diff > 1000 {
		t.Errorf("timestamp %d ms, want about %d ms since the epoch", ms, want)
	}
}

// 每次开战生成一个新的 run_id；没开过战的房间没有 run_id。
func TestFightStartAssignsRunID(t *testing.T) {
	room := New("room_1", Config{})
	if room.runID != 0 {
		t.Fatalf("new room runID=%d, want 0 before any fight", room.runID)
	}
	room.enterPhase(phaseFighting)
	first := room.runID
	if first == 0 {
		t.Fatal("entering fighting did not assign a run_id")
	}
	room.enterPhase(phaseFighting)
	if room.runID == first {
		t.Error("a second fight reused the previous run_id; every attempt is its own run")
	}
}
