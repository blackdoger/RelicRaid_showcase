package match

import (
	"errors"
	"relicraid/internal/occupancy"
	"testing"
)

// testRoom 代替真房间：match 只转发房间、从不调用它的方法，测试只比较指针。
type testRoom struct{ id string }

// errBuildFailed 代替管理 G 的建房失败原因（match 不认识 manager 的错误）。
var errBuildFailed = errors.New("build failed")

// 直接调用 Matcher 的方法，不启动 G：spawn 被替换为记录，结果完全确定。
func newRecordingMatcher() (*Matcher[*testRoom], *[][]Entry[*testRoom]) {
	var spawned [][]Entry[*testRoom]
	m := New[*testRoom](nil, &occupancy.Registry{})
	m.spawn = func(members []Entry[*testRoom]) { spawned = append(spawned, members) }
	return m, &spawned
}

func entryFor(playerID, connID int) (Entry[*testRoom], chan Result[*testRoom]) {
	reply := make(chan Result[*testRoom], 1)
	return Entry[*testRoom]{PlayerID: playerID, ConnID: connID, Reply: reply}, reply
}

func TestMatcherEnqueuePairsInArrivalOrder(t *testing.T) {
	m, spawned := newRecordingMatcher()
	a, _ := entryFor(1001, 41)
	b, _ := entryFor(1002, 58)
	c, _ := entryFor(1003, 63)

	m.onEnqueue(a)
	if len(*spawned) != 0 || m.queue.len() != 1 {
		t.Fatalf("after one player: spawned=%d queued=%d, want 0 and 1", len(*spawned), m.queue.len())
	}
	m.onEnqueue(b)
	if len(*spawned) != 1 || !samePair(m, (*spawned)[0], a, b) {
		t.Fatalf("after two players: spawned=%v, want one pair [1001 1002] in arrival order", *spawned)
	}
	if m.queue.len() != 0 {
		t.Fatalf("queue len=%d after pairing, want 0", m.queue.len())
	}
	m.onEnqueue(c)
	if len(*spawned) != 1 || m.queue.len() != 1 {
		t.Fatalf("third player: spawned=%d queued=%d, want 1 and 1", len(*spawned), m.queue.len())
	}
	// 三人都处于某个阶段（建房中或排队中），都必须标记为占用。
	for _, p := range []int{1001, 1002, 1003} {
		if !isOccupied(m, p) {
			t.Errorf("player %d not marked occupied", p)
		}
	}
}

func TestMatcherEnqueueRejectsOccupiedPlayer(t *testing.T) {
	for _, scenario := range []struct {
		name  string
		setup func(m *Matcher[*testRoom])
	}{
		// 同一玩家的另一台设备在他排队时来排队。
		{name: "while_queued", setup: func(m *Matcher[*testRoom]) {
			e, _ := entryFor(1001, 41)
			m.onEnqueue(e)
		}},
		// 已被配对、跑腿 G 正在建房：已不在队列里，但仍然占用。
		{name: "while_building", setup: func(m *Matcher[*testRoom]) {
			a, _ := entryFor(1001, 41)
			b, _ := entryFor(1002, 58)
			m.onEnqueue(a)
			m.onEnqueue(b)
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			m, spawned := newRecordingMatcher()
			scenario.setup(m)
			pairsBefore, queuedBefore := len(*spawned), m.queue.len()

			dup, reply := entryFor(1001, 72)
			m.onEnqueue(dup)
			select {
			case r := <-reply:
				if r.Err != ErrAlreadyQueued || r.Room != nil {
					t.Errorf("reply=%+v, want ErrAlreadyQueued without a room", r)
				}
			default:
				t.Fatal("occupied player received no rejection")
			}
			if len(*spawned) != pairsBefore || m.queue.len() != queuedBefore {
				t.Errorf("rejected request changed state: spawned %d→%d queued %d→%d", pairsBefore, len(*spawned), queuedBefore, m.queue.len())
			}
			// 再来一个新玩家：不能和被拒绝的那条连接配成一对。
			other, _ := entryFor(1003, 80)
			m.onEnqueue(other)
			for _, pair := range *spawned {
				for _, member := range pair {
					if member.ConnID == 72 {
						t.Fatal("rejected connection was paired")
					}
				}
			}
		})
	}
}

func TestMatcherCancel(t *testing.T) {
	m, spawned := newRecordingMatcher()
	a, _ := entryFor(1001, 41)
	m.onEnqueue(a)

	// 同一玩家另一条连接的迟到取消：不能删掉 41 的排队。
	m.onCancel(1001, 999)
	if m.queue.len() != 1 {
		t.Fatal("cancel from another connection removed the queued entry")
	}
	if !isOccupied(m, 1001) {
		t.Fatal("cancel from another connection released the occupation")
	}

	m.onCancel(1001, 41)
	if m.queue.len() != 0 {
		t.Fatal("queued player's own cancel did not remove the entry")
	}
	if isOccupied(m, 1001) {
		t.Fatal("cancelled player still occupied; they could never queue again")
	}
	again, _ := entryFor(1001, 42)
	m.onEnqueue(again)
	if m.queue.len() != 1 {
		t.Fatal("cancelled player could not queue again")
	}

	// 已被配对（建房中）再取消：取消消息晚到了一步，玩家已不在队列，仍处于建房阶段，占用必须保留。
	b, _ := entryFor(1002, 58)
	m.onEnqueue(b)
	if len(*spawned) != 1 {
		t.Fatalf("expected a pair, spawned=%d", len(*spawned))
	}
	m.onCancel(1002, 58)
	if !isOccupied(m, 1002) {
		t.Fatal("late cancel after pairing released the occupation while the room is being built")
	}
}

func TestMatcherBuiltSuccess(t *testing.T) {
	m, spawned := newRecordingMatcher()
	a, replyA := entryFor(1001, 41)
	b, replyB := entryFor(1002, 58)
	m.onEnqueue(a)
	m.onEnqueue(b)
	room := &testRoom{id: "room_11"}

	m.onBuilt(matchBuilt[*testRoom]{members: (*spawned)[0], result: Result[*testRoom]{Room: room}})

	for name, ch := range map[string]chan Result[*testRoom]{"1001": replyA, "1002": replyB} {
		select {
		case r := <-ch:
			if r.Err != nil || r.Room != room {
				t.Errorf("player %s reply=%+v, want the built room", name, r)
			}
		default:
			t.Errorf("player %s received no match result", name)
		}
	}
	// 建房成功：两人进入"已进房"阶段，占用保留。
	for _, p := range []int{1001, 1002} {
		if !isOccupied(m, p) {
			t.Errorf("player %d released after a successful build; another device could queue and join a second room", p)
		}
	}
}

func TestMatcherBuiltFailure(t *testing.T) {
	m, spawned := newRecordingMatcher()
	a, replyA := entryFor(1001, 41)
	b, replyB := entryFor(1002, 58)
	m.onEnqueue(a)
	m.onEnqueue(b)

	m.onBuilt(matchBuilt[*testRoom]{members: (*spawned)[0], result: Result[*testRoom]{Err: errBuildFailed}})

	for name, ch := range map[string]chan Result[*testRoom]{"1001": replyA, "1002": replyB} {
		select {
		case r := <-ch:
			if r.Err == nil || r.Room != nil {
				t.Errorf("player %s reply=%+v, want an error without a room", name, r)
			}
		default:
			t.Errorf("player %s received no failure reply", name)
		}
	}
	// 建房失败：两人不在任何阶段，必须释放，否则永远不能再排队。
	for _, p := range []int{1001, 1002} {
		if isOccupied(m, p) {
			t.Errorf("player %d still occupied after a failed build", p)
		}
	}
	a2, _ := entryFor(1001, 70)
	b2, _ := entryFor(1002, 71)
	m.onEnqueue(a2)
	m.onEnqueue(b2)
	if len(*spawned) != 2 {
		t.Fatalf("players could not be matched again after a failed build: spawned=%d", len(*spawned))
	}
}

// 每次排队申请的 reply 最终恰好收到一个结果：取消成功→ErrMatchCancelled；被拒绝→拒绝原因；被配对→建房结果。
// 取消失败（另一条连接的迟到取消、已被配对后的晚到取消、重复取消）不能再往 reply 发任何东西。
func TestMatcherCancelRepliesExactlyOnce(t *testing.T) {
	expectNothing := func(t *testing.T, name string, ch chan Result[*testRoom]) {
		t.Helper()
		select {
		case r := <-ch:
			t.Fatalf("%s received an extra result %+v; each request must get exactly one", name, r)
		default:
		}
	}

	t.Run("cancelled_while_queued", func(t *testing.T) {
		m, _ := newRecordingMatcher()
		a, replyA := entryFor(1001, 41)
		m.onEnqueue(a)

		m.onCancel(1001, 999) // 另一条连接的迟到取消
		expectNothing(t, "1001(41) after a foreign cancel", replyA)

		m.onCancel(1001, 41)
		select {
		case r := <-replyA:
			if r.Room != nil || !errors.Is(r.Err, ErrMatchCancelled) {
				t.Fatalf("cancel reply=%+v, want ErrMatchCancelled without a room", r)
			}
		default:
			t.Fatal("successful cancel sent no result; the connection would wait forever")
		}

		m.onCancel(1001, 41) // 重复取消
		expectNothing(t, "1001(41) after a repeated cancel", replyA)
	})

	t.Run("cancel_after_pairing_waits_for_build_result", func(t *testing.T) {
		m, spawned := newRecordingMatcher()
		a, replyA := entryFor(1001, 41)
		b, replyB := entryFor(1002, 58)
		m.onEnqueue(a)
		m.onEnqueue(b)

		m.onCancel(1001, 41) // 已被配对：取消晚了一步
		expectNothing(t, "1001(41) after a late cancel", replyA)

		room := &testRoom{id: "room_11"}
		m.onBuilt(matchBuilt[*testRoom]{members: (*spawned)[0], result: Result[*testRoom]{Room: room}})
		for name, ch := range map[string]chan Result[*testRoom]{"1001": replyA, "1002": replyB} {
			select {
			case r := <-ch:
				if r.Err != nil || r.Room != room {
					t.Errorf("player %s reply=%+v, want the built room", name, r)
				}
			default:
				t.Errorf("player %s received no build result", name)
			}
			expectNothing(t, "player "+name+" after the build result", ch)
		}
	})
}

func isOccupied(m *Matcher[*testRoom], id int) bool {
	lease, ok := m.occupied.Acquire(id)
	lease.Release()
	return !ok
}
func samePair(m *Matcher[*testRoom], got []Entry[*testRoom], a, b Entry[*testRoom]) bool {
	if len(got) != 2 {
		return false
	}
	for i, want := range []Entry[*testRoom]{a, b} {
		if !m.occupied.Owns(want.PlayerID, got[i].Lease) {
			return false
		}
		want.Lease = got[i].Lease
		if got[i] != want {
			return false
		}
	}
	return true
}
