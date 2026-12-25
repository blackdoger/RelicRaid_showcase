package raid

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strconv"
	"testing"
	"time"
)

type roomResourceSample struct {
	goroutines int
	heapBytes  uint64
}

func sampleRoomResources() roomResourceSample {
	runtime.GC()
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	return roomResourceSample{
		goroutines: runtime.NumGoroutine(),
		heapBytes:  memory.HeapAlloc,
	}
}

func writeRoomHeapProfile(t *testing.T, path string) {
	t.Helper()
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	profile, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writeErr := pprof.WriteHeapProfile(profile)
	closeErr := profile.Close()
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
}

func observeRunningEmptyRooms(t *testing.T, count int, profilePath string) roomResourceSample {
	t.Helper()
	rooms := make([]*Room, 0, count)
	defer func() {
		for _, room := range rooms {
			close(room.inbox)
		}
		deadline := time.NewTimer(3 * time.Second)
		defer deadline.Stop()
		for _, room := range rooms {
			select {
			case <-room.done:
			case <-deadline.C:
				t.Fatalf("room %s did not stop", room.id)
			}
		}
	}()
	for index := 0; index < count; index++ {
		room := New(fmt.Sprintf("resource_%d", index), Config{})
		rooms = append(rooms, room)
		go room.Run()
	}
	for _, room := range rooms {
		reply := make(chan bool, 1)
		room.inbox <- roomMsg{kind: roomMsgRecycleCheck, recycleReply: reply}
		select {
		case allowed := <-reply:
			if allowed {
				t.Fatal("fixed test room unexpectedly allowed automatic recycling")
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("room %s did not start processing", room.id)
		}
	}
	time.Sleep(1100 * time.Millisecond)
	sample := sampleRoomResources()
	writeRoomHeapProfile(t, profilePath)
	runtime.KeepAlive(rooms)
	return sample
}

func TestEmptyRoomResourceLifecycle(t *testing.T) {
	const count = 100
	baseline := sampleRoomResources()
	active := observeRunningEmptyRooms(t, count, "")
	after := sampleRoomResources()
	t.Logf("Go=%s OS=%s arch=%s GOMAXPROCS=%d rooms=%d recycleCh=nil idle=1.1s", runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), count)
	for _, phase := range []struct {
		name   string
		sample roomResourceSample
	}{
		{name: "baseline", sample: baseline},
		{name: "active", sample: active},
		{name: "after_exit", sample: after},
	} {
		t.Logf("%s goroutines=%d heap_alloc_bytes=%d goroutine_delta=%+d heap_delta_bytes=%+d",
			phase.name, phase.sample.goroutines, phase.sample.heapBytes,
			phase.sample.goroutines-baseline.goroutines, int64(phase.sample.heapBytes)-int64(baseline.heapBytes))
	}
	t.Log("All samples follow explicit GC. This measures a test process, without HTTP, manager, clients or player data. HeapAlloc excludes goroutine stacks and is not process RSS. Deltas are observations, not fixed per-room costs or capacity limits.")
}

func TestEmptyRoomResourceCycles(t *testing.T) {
	const count = 100
	cycles := 10
	if configured := os.Getenv("RELICRAID_RESOURCE_CYCLES"); configured != "" {
		parsed, err := strconv.Atoi(configured)
		if err != nil || parsed < 1 {
			t.Fatal("RELICRAID_RESOURCE_CYCLES must be a positive integer")
		}
		cycles = parsed
	}
	samples := make([]struct {
		active roomResourceSample
		after  roomResourceSample
	}, cycles)
	profileDirectory := os.Getenv("RELICRAID_RESOURCE_PROFILE_DIR")
	if profileDirectory != "" {
		writeRoomHeapProfile(t, filepath.Join(profileDirectory, "baseline.pprof"))
	}
	baseline := sampleRoomResources()
	for cycle := range samples {
		activeProfile := ""
		if profileDirectory != "" && cycle == 0 {
			activeProfile = filepath.Join(profileDirectory, "active.pprof")
		}
		samples[cycle].active = observeRunningEmptyRooms(t, count, activeProfile)
		samples[cycle].after = sampleRoomResources()
		if profileDirectory != "" && (cycle == 0 || cycle == 9 || (cycle+1)%50 == 0 || cycle == cycles-1) {
			writeRoomHeapProfile(t, filepath.Join(profileDirectory, fmt.Sprintf("after_%03d.pprof", cycle+1)))
		}
	}
	if profileDirectory != "" {
		time.Sleep(3100 * time.Millisecond)
		settled := sampleRoomResources()
		writeRoomHeapProfile(t, filepath.Join(profileDirectory, "settled.pprof"))
		t.Logf("settled_after_3.1s goroutines=%d heap_alloc_bytes=%d", settled.goroutines, settled.heapBytes)
	}
	t.Logf("Go=%s OS=%s arch=%s GOMAXPROCS=%d rooms_per_cycle=%d cycles=%d recycleCh=nil idle_per_cycle=1.1s", runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), count, cycles)
	t.Logf("baseline goroutines=%d heap_alloc_bytes=%d", baseline.goroutines, baseline.heapBytes)
	for cycle, sample := range samples {
		t.Logf("cycle=%d active_goroutines=%d active_heap_bytes=%d after_goroutines=%d after_heap_bytes=%d after_heap_delta_bytes=%+d",
			cycle+1, sample.active.goroutines, sample.active.heapBytes,
			sample.after.goroutines, sample.after.heapBytes, int64(sample.after.heapBytes)-int64(baseline.heapBytes))
	}
	t.Log("All cycles run in the same test process; no room references are saved between cycles. All samples follow explicit GC and logging occurs after measurement. This observes fixed empty rooms with no HTTP, manager, clients or player data; it does not establish a capacity limit or prove absence of leaks.")
	if profileDirectory != "" {
		t.Logf("Heap profiles written to %s; MemProfileRate=%d. Profiling and extra GC perturb allocation totals; use this run for attribution, not comparison of absolute memory with unprofiled runs.", profileDirectory, runtime.MemProfileRate)
	}
}
