package match

import (
	"errors"
	"relicraid/internal/occupancy"
	"syscall"
	"testing"
	"time"
)

func processCPU() time.Duration {
	var ru syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// buildCall 是跑腿 G 的一次建房调用：测试 G 扮演管理 G，从 reply 交回结果之前，这个跑腿 G 一直阻塞。
type buildCall struct {
	members []Entry[*testRoom]
	reply   chan<- Result[*testRoom]
}

func startMatcher(t *testing.T) (*Matcher[*testRoom], chan buildCall) {
	t.Helper()
	builds := make(chan buildCall)
	m := New(func(members []Entry[*testRoom]) Result[*testRoom] {
		reply := make(chan Result[*testRoom], 1)
		builds <- buildCall{members: members, reply: reply}
		return <-reply
	}, &occupancy.Registry{})
	go m.Run()
	return m, builds
}

// within 在另一个 G 里调用 f（Enqueue / Cancel 会阻塞到匹配 G 收下），1 秒内没返回就失败。
func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		f()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("matcher is not receiving requests (%s)", what)
	}
}

func enqueue(t *testing.T, m *Matcher[*testRoom], e Entry[*testRoom]) {
	t.Helper()
	within(t, "enqueue", func() { m.Enqueue(e) })
}

func cancel(t *testing.T, m *Matcher[*testRoom], playerID, connID int) {
	t.Helper()
	within(t, "cancel", func() { m.Cancel(playerID, connID) })
}

func receiveBuild(t *testing.T, builds chan buildCall) buildCall {
	t.Helper()
	select {
	case b := <-builds:
		return b
	case <-time.After(time.Second):
		t.Fatal("matcher did not call build through an errand G")
	}
	return buildCall{}
}

func waitReply(t *testing.T, name string, ch chan Result[*testRoom]) Result[*testRoom] {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(time.Second):
		t.Fatalf("%s received no match result", name)
	}
	return Result[*testRoom]{}
}

func waitDone(t *testing.T, done <-chan struct{}, why string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("matcher did not exit: %s", why)
	}
}

func TestMatcherRunPairsAndRelays(t *testing.T) {
	m, builds := startMatcher(t)
	a, replyA := entryFor(1001, 41)
	b, replyB := entryFor(1002, 58)
	enqueue(t, m, a)
	enqueue(t, m, b)

	req := receiveBuild(t, builds)
	if !samePair(m, req.members, a, b) {
		t.Fatalf("build members=%v, want [1001 1002]", req.members)
	}
	room := &testRoom{id: "room_11"}
	req.reply <- Result[*testRoom]{Room: room}
	for name, ch := range map[string]chan Result[*testRoom]{"1001": replyA, "1002": replyB} {
		if r := waitReply(t, name, ch); r.Err != nil || r.Room != room {
			t.Errorf("player %s reply=%+v, want the built room", name, r)
		}
	}
	m.Close()
	waitDone(t, m.Done(), "requests closed and no errand outstanding")
}

func TestMatcherRunCancelThenShutdown(t *testing.T) {
	m, builds := startMatcher(t)
	a, replyA := entryFor(1001, 41)
	enqueue(t, m, a)
	cancel(t, m, 1001, 41)
	// 取消后同一玩家能再次排队，说明取消真的经由 run 交给了 onCancel。
	again, replyAgain := entryFor(1001, 42)
	b, _ := entryFor(1002, 58)
	enqueue(t, m, again)
	enqueue(t, m, b)
	req := receiveBuild(t, builds)
	if req.members[0].ConnID != 42 {
		t.Fatalf("paired connection %d, want the re-queued connection 42", req.members[0].ConnID)
	}
	req.reply <- Result[*testRoom]{Room: &testRoom{id: "room_11"}}
	waitReply(t, "1001(42)", replyAgain)
	// 被取消的申请恰好收到一次 ErrMatchCancelled，不能收到别人的房间。
	if r := waitReply(t, "1001(41)", replyA); r.Room != nil || !errors.Is(r.Err, ErrMatchCancelled) {
		t.Fatalf("cancelled connection 41 received %+v, want ErrMatchCancelled", r)
	}
	m.Close()
	waitDone(t, m.Done(), "requests closed and no errand outstanding")
}

// 停服：requests 关闭时还有一个跑腿 G 在等管理 G 回复。匹配 G 必须等它回来、把结果交给成员后才退出，
// 等待期间不能因为反复读到已关闭的 requests 而空转。
func TestMatcherRunWaitsForErrandsOnShutdown(t *testing.T) {
	m, builds := startMatcher(t)
	a, replyA := entryFor(1001, 41)
	b, replyB := entryFor(1002, 58)
	enqueue(t, m, a)
	enqueue(t, m, b)
	req := receiveBuild(t, builds) // 跑腿 G 已发出请求，正在等回复

	m.Close()
	cpuBefore := processCPU()
	select {
	case <-m.Done():
		t.Fatal("matcher exited while an errand G was still out; it would block forever handing back its result")
	case <-time.After(300 * time.Millisecond):
	}
	if used := processCPU() - cpuBefore; used > 150*time.Millisecond {
		t.Errorf("process used %v CPU in 300ms of waiting; the loop is spinning on the closed requests channel", used)
	}

	req.reply <- Result[*testRoom]{Err: errBuildFailed}
	for name, ch := range map[string]chan Result[*testRoom]{"1001": replyA, "1002": replyB} {
		if r := waitReply(t, name, ch); r.Err == nil {
			t.Errorf("player %s reply=%+v, want the failure handed back during shutdown", name, r)
		}
	}
	waitDone(t, m.Done(), "the last errand returned after requests were closed")
}
