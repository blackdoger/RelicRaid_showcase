package raid

import (
	"sync"
	"testing"
	"time"

	"relicraid/internal/protocol"
)

// fakeClock 是测试里可以拨动的时钟。测试 G 拨，房间 G 读，所以要加锁，否则就是数据竞争。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// startTimedRoom 启动一个使用可拨时钟的房间 G。名单上的人都有席位，online 里的人此刻在线（玩家 p 用连接 p）。
func startTimedRoom(t *testing.T, phase roomPhase, roster []int, online []int) (*Room, map[int]chan protocol.ResponseJson, *fakeClock) {
	t.Helper()
	return startTimedRoomWith(t, phase, roster, online, nil)
}

// startTimedRoomWith 同 startTimedRoom，setup 在 go Run() 之前修改房间（如设置 leases），之后房间归房间 G。
func startTimedRoomWith(t *testing.T, phase roomPhase, roster []int, online []int, setup func(*Room)) (*Room, map[int]chan protocol.ResponseJson, *fakeClock) {
	t.Helper()
	clock := &fakeClock{t: fixedNow}
	room, sends := startFightRoomStopped(t, phase, roster, online)
	room.now = clock.now
	room.deadline = time.Time{}
	if setup != nil {
		setup(room)
	}
	go room.Run()
	var once sync.Once
	stops[room] = func() {
		once.Do(func() {
			close(room.inbox)
			select {
			case <-room.done:
			case <-time.After(2 * time.Second):
				t.Error("room did not stop")
			}
		})
	}
	t.Cleanup(stops[room])
	return room, sends, clock
}

// stops 记录每个计时房间的收尾函数（只关一次），测试中途要读房间字段时先调用它。测试串行运行，不需要加锁。
var stops = map[*Room]func(){}

// tick 让房间推进一个 tick（tick 里会检查截止时刻），并返回这期间推给 player 的事件。
// 推进之后 player 再发一条 text 作同步点：读到这条 text 时，tick 里推出的事件一定已经在它前面到了。
// 例外：这个 tick 让一局结束时，player 随即被踢出，那条 text 不会再被处理，读到 phase=finished 就返回。
func tick(t *testing.T, room *Room, sends map[int]chan protocol.ResponseJson, player int) []protocol.ResponseJson {
	t.Helper()
	stepTicks(t, room, 1)
	room.inbox <- roomMsg{kind: roomMsgText, connID: player, playerID: player, data: "tick"}
	var events []protocol.ResponseJson
	for {
		resp := next(t, sends[player], "tick")
		if resp.Type == "text" && resp.Data == "tick" {
			return events
		}
		events = append(events, resp)
		if resp.Type == "phase" && resp.Phase == "finished" {
			return events
		}
	}
}

func wantNoEvents(t *testing.T, events []protocol.ResponseJson, when string) {
	t.Helper()
	if len(events) != 0 {
		t.Errorf("%s: got %+v, want no phase change", when, events)
	}
}

func wantFinished(t *testing.T, events []protocol.ResponseJson, when string) {
	t.Helper()
	// 不比较 Tick：结束发生在哪个 tick 由测试推进了几次决定，这里只关心结果。
	if len(events) != 1 || events[0].Type != "phase" || events[0].Phase != "finished" || events[0].RemainingMs != 0 {
		t.Errorf("%s: got %+v, want exactly one phase=finished", when, events)
	}
}

// 名单不全满 20 秒就解散；19 秒时还在等。
func TestWaitingDissolvesAfterRosterIncomplete(t *testing.T) {
	room, sends, clock := startTimedRoom(t, phaseWaiting, []int{1001, 1002}, []int{1001})
	wantNoEvents(t, tick(t, room, sends, 1001), "start")
	clock.advance(rosterWaitLimit - time.Second)
	wantNoEvents(t, tick(t, room, sends, 1001), "19s incomplete")
	clock.advance(time.Second)
	wantFinished(t, tick(t, room, sends, 1001), "20s incomplete")
}

// 名单一旦齐全，计时清零；之后有人掉线，从掉线那一刻重新计 20 秒，不累计之前不全的时间。
func TestWaitingTimerRestartsAfterRosterCompletes(t *testing.T) {
	room, sends, clock := startTimedRoom(t, phaseWaiting, []int{1001, 1002}, []int{1001})
	wantNoEvents(t, tick(t, room, sends, 1001), "start")
	clock.advance(15 * time.Second)
	if result := joinRoom(t, room, 77, 1002); result.Err != nil {
		t.Fatalf("1002 join after 15s: %v", result.Err)
	}
	wantNoEvents(t, tick(t, room, sends, 1001), "roster complete")
	clock.advance(10 * time.Second) // 距最初不全已 25 秒，但中间齐全过
	wantNoEvents(t, tick(t, room, sends, 1001), "complete for 10s")

	room.inbox <- roomMsg{kind: roomMsgDisconnect, connID: 77, playerID: 1002}
	wantNoEvents(t, tick(t, room, sends, 1001), "1002 just dropped")
	clock.advance(rosterWaitLimit - time.Second)
	wantNoEvents(t, tick(t, room, sends, 1001), "19s after drop")
	clock.advance(time.Second)
	wantFinished(t, tick(t, room, sends, 1001), "20s after drop")
}

// 到齐之后不设等待上限：两人都在线、迟迟不进雾门，房间一直等，之后照样能开战。
func TestWaitingWithWholeRosterNeverDissolves(t *testing.T) {
	room, sends, clock := startTimedRoom(t, phaseWaiting, []int{1001, 1002}, []int{1001, 1002})
	wantNoEvents(t, tick(t, room, sends, 1001), "start")
	clock.advance(10 * time.Minute)
	wantNoEvents(t, tick(t, room, sends, 1001), "10 minutes idle")
	room.inbox <- roomMsg{kind: roomMsgEnterBoss, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	if got := next(t, sends[1001], "1001"); got.Type != "phase" || got.Phase != "fighting" {
		t.Errorf("enter_boss after a long wait: got %+v, want phase fighting", got)
	}
}

// 战斗 3 分钟到点判失败。到点之后才到达的攻击不能再砍：房间先检查截止，再处理这条攻击。
func TestFightTimesOut(t *testing.T) {
	room, sends, clock := startTimedRoom(t, phaseWaiting, []int{1001, 1002}, []int{1001, 1002})
	room.inbox <- roomMsg{kind: roomMsgEnterBoss, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	if got := next(t, sends[1001], "1001"); got.Phase != "fighting" {
		t.Fatalf("got %+v, want phase fighting", got)
	}
	clock.advance(fightDuration - time.Millisecond)
	room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	if got := next(t, sends[1001], "1001"); got.Type != "action" {
		t.Fatalf("attack 1ms before the deadline: got %+v, want the attack to start (action)", got)
	}
	clock.advance(time.Millisecond)
	room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	if got := next(t, sends[1001], "1001"); got.Type != "phase" || got.Phase != "finished" {
		t.Fatalf("attack at the deadline: first got %+v, want phase finished", got)
	}
	// 一局结束随即踢出，这条到点的攻击不再被处理（不会扣血，也不会再回任何东西）。
	select {
	case reason := <-kickOf[room][1001]:
		if reason != KickRunOver {
			t.Errorf("after the deadline: kicked reason=%d, want KickRunOver", reason)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("after the deadline: 1001 was not sent back to the lobby")
	}
}

// startRewardingRoom 让房间经最后一刀进入领奖阶段（截止时刻按可拨时钟设定），并读掉这两条事件。
func startRewardingRoom(t *testing.T, online []int) (*Room, map[int]chan protocol.ResponseJson, *fakeClock) {
	t.Helper()
	return startRewardingRoomWith(t, online, 0, nil)
}

// startRewardingRoomWith 同 startRewardingRoom：开战后先把时钟拨过 fightFor 再开始打（击杀时刻 = 开战时刻 + fightFor），
// setup 在 go Run() 之前修改房间（如注入结算函数、固定种子）。
func startRewardingRoomWith(t *testing.T, online []int, fightFor time.Duration, setup func(*Room)) (*Room, map[int]chan protocol.ResponseJson, *fakeClock) {
	t.Helper()
	// 打死 boss 要 bossMaxHP/attackDamage 刀，每刀耗耐力：给足耐力，测试只关心进入领奖阶段之后的事。
	hits := bossMaxHP / attackDamage
	tries := 20 * hits // 1001 是目标时空闲出手会被读、被打断；目标由 run_id 随机，实测 80 次最多 484 次出手
	room, sends, clock := startTimedRoomWith(t, phaseWaiting, []int{1001, 1002}, []int{1001, 1002}, func(r *Room) {
		r.players[1001].stamina = tries * attackSpec().stamina // 被打断的刀也耗耐力
		for _, p := range []int{1001, 1002} {
			r.players[p].hp = 1 << 30 // 被 boss 打死会进 wiped；这里只关心领奖阶段
		}
		if setup != nil {
			setup(r)
		}
	})
	room.inbox <- roomMsg{kind: roomMsgEnterBoss, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	clock.advance(fightFor)
	// 每一刀都等整段动作做完（前摇+判定+后摇）再出下一刀：动作中途、预输入窗口之外按的会被丢掉。
	// 边打边取走事件：下行队列只有 32 格，攒着不读会被当成慢客户端踢掉。
	// boss 会打断玩家的攻击（硬直），所以打到出现 rewarding 为止，而不是正好 hits 刀。
	rewarding := map[int]bool{}
	for i := 0; i < tries && !(rewarding[1001] && rewarding[1002]); i++ {
		room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1001, playerID: 1001}
		stepTicks(t, room, attackTotal()+1)
		for _, p := range []int{1001, 1002} {
			for _, e := range drain(sends[p]) {
				rewarding[p] = rewarding[p] || (e.Type == "phase" && e.Phase == "rewarding")
			}
		}
	}
	if !rewarding[1001] || !rewarding[1002] {
		t.Fatalf("after %d attacks saw rewarding %v, want both players told", tries, rewarding)
	}
	for _, p := range []int{1001, 1002} {
		found := false
		for _, o := range online {
			found = found || o == p
		}
		if !found {
			room.inbox <- roomMsg{kind: roomMsgDisconnect, connID: p, playerID: p}
		}
	}
	return room, sends, clock
}

// 领奖 2 分钟到期结束。
func TestRewardingTimesOut(t *testing.T) {
	room, sends, clock := startRewardingRoom(t, []int{1001, 1002})
	clock.advance(rewardDuration - time.Second)
	wantNoEvents(t, tick(t, room, sends, 1001), "1m59s into rewarding")
	clock.advance(time.Second)
	wantFinished(t, tick(t, room, sends, 1001), "2m into rewarding")
}

// 全员主动离开，领奖立刻结束；有人只是掉线（保留期内可能回来领），就继续等到限时。
func TestRewardingEndsWhenEveryoneLeft(t *testing.T) {
	t.Run("all_left", func(t *testing.T) {
		room, _, _ := startRewardingRoom(t, []int{1001, 1002})
		room.inbox <- roomMsg{kind: roomMsgLeave, connID: 1001, playerID: 1001}
		room.inbox <- roomMsg{kind: roomMsgLeave, connID: 1002, playerID: 1002}
		stepTicks(t, room, 1)
		stopAndCheckPhase(t, room, phaseFinished)
	})
	t.Run("one_left_one_dropped", func(t *testing.T) {
		room, _, _ := startRewardingRoom(t, []int{1001})
		room.inbox <- roomMsg{kind: roomMsgLeave, connID: 1001, playerID: 1001}
		stepTicks(t, room, 1)
		stopAndCheckPhase(t, room, phaseRewarding)
	})
}

// stopAndCheckPhase 关掉房间 G 再读阶段：房间 G 退出后测试 G 才能访问它的字段。
func stopAndCheckPhase(t *testing.T, room *Room, want roomPhase) {
	t.Helper()
	stops[room]()
	if room.phase != want {
		t.Errorf("phase=%s, want %s", phaseNames[room.phase], phaseNames[want])
	}
}

// 两个参数之间的约束：战斗中掉线的人，在战斗结束前一定还没被清掉席位。
// 以后单独改了其中一个，这个测试会提醒你重新考虑。
func TestFightLimitWithinRetention(t *testing.T) {
	if fightDuration > playerRententime {
		t.Errorf("fightDuration=%v > playerRententime=%v: a player dropped early in the fight could lose the seat before it ends", fightDuration, playerRententime)
	}
}
