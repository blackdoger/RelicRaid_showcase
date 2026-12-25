package raid

import (
	"testing"
	"time"

	"relicraid/internal/protocol"
)

// readUntilSync 读这条下行队列，直到收到内容为 data 的 text，返回之前收到的其他事件。
// 动作不会在 inbox 里立刻执行，所以"发动作、再发 text"之后读到 text 时，动作的结果还不应该出现。
func readUntilSync(t *testing.T, send <-chan protocol.ResponseJson, data string) []protocol.ResponseJson {
	t.Helper()
	var events []protocol.ResponseJson
	for {
		resp := next(t, send, "sync")
		if resp.Type == "text" && resp.Data == data {
			return events
		}
		events = append(events, resp)
	}
}

func countType(events []protocol.ResponseJson, typ string) int {
	n := 0
	for _, e := range events {
		if e.Type == typ {
			n++
		}
	}
	return n
}

// 动作到达 inbox 不会立刻执行，要等下一个 tick；text 不进缓冲，照旧立即处理。
func TestActionWaitsForNextTick(t *testing.T) {
	room, sends := startFightRoom(t, phaseFighting, bossMaxHP, []int{1001}, []int{1001})
	room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1001, playerID: 1001}
	room.inbox <- roomMsg{kind: roomMsgText, connID: 1001, playerID: 1001, data: "before tick"}
	if events := readUntilSync(t, sends[1001], "before tick"); len(events) != 0 {
		t.Fatalf("before any tick: got %+v, want the attack still buffered", events)
	}
	stepTicks(t, room, 1)
	if got := next(t, sends[1001], "after tick"); got.Type != "action" || got.Tick != 1 {
		t.Errorf("after one tick: got %+v, want the attack to start (action) on tick 1", got)
	}
}

// 放进缓冲时阶段就不对：不用等 tick，立刻回 wrong_phase（早一点的反馈），也不占缓冲。
func TestWrongPhaseRejectedWithoutWaitingForTick(t *testing.T) {
	room, sends := startFightRoom(t, phaseWaiting, 0, []int{1001}, []int{1001})
	room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1001, playerID: 1001}
	room.inbox <- roomMsg{kind: roomMsgText, connID: 1001, playerID: 1001, data: "sync"}
	events := readUntilSync(t, sends[1001], "sync")
	if len(events) != 1 || events[0].Code != "wrong_phase" {
		t.Fatalf("attack in waiting before any tick: got %+v, want one wrong_phase", events)
	}
	stepTicks(t, room, 3)
	wantQuiet(t, sends[1001], "the rejected attack must not be buffered and run later")
}

// 每个玩家每个 tick 只执行一条；多的顺延到后面的 tick；缓冲最多 inputBufferLimit 条，再多的丢掉。
// 用领奖测：claim 是瞬时动作（攻击有动作时长，后几条会被状态机挡掉，测不出缓冲本身）。
// 第一条 claim 派出跑腿 G、结算到测试结束才回来（settleUntilTestEnds），所以没有回复；之后每条都同步回 claim_pending。
func TestInputBufferOnePerTickAndLimit(t *testing.T) {
	room, sends := startFightRoom(t, phaseRewarding, 0, []int{1001}, []int{1001})
	for i := 0; i < inputBufferLimit+2; i++ {
		room.inbox <- roomMsg{kind: roomMsgClaim, connID: 1001, playerID: 1001}
	}
	stepTicks(t, room, 1)
	wantQuiet(t, sends[1001], "tick 1: the first claim is settling, no reply yet")
	for tick := 2; tick <= inputBufferLimit; tick++ {
		stepTicks(t, room, 1)
		got := next(t, sends[1001], "buffered claim")
		if got.Type != "error" || got.Code != "claim_pending" {
			t.Fatalf("tick %d: got %+v, want exactly one claim_pending", tick, got)
		}
		wantQuiet(t, sends[1001], "a second action in the same tick")
	}
	stepTicks(t, room, 3)
	wantQuiet(t, sends[1001], "actions beyond the buffer limit must be dropped, not run later")
}

// 同一个 tick 里的输入按 playerID 结算，和到达先后无关：1002 先到，结算仍是 1001 先。
func TestSameTickOrderedByPlayerID(t *testing.T) {
	room, sends := startFightRoom(t, phaseFighting, bossMaxHP, []int{1001, 1002}, []int{1001, 1002})
	room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1002, playerID: 1002}
	room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	first, second := next(t, sends[1001], "first"), next(t, sends[1001], "second")
	if first.Type != "action" || second.Type != "action" || first.PlayerID != 1001 || second.PlayerID != 1002 {
		t.Errorf("attack order in one tick = %d then %d, want 1001 then 1002", first.PlayerID, second.PlayerID)
	}
	if first.Tick != second.Tick {
		t.Errorf("same-tick attacks stamped %d and %d, want the same tick", first.Tick, second.Tick)
	}
}

// 同一个 tick 里两人都打出"最后一刀"：判定帧落在同一个 tick，按 playerID 先结算 1001，boss 死、进入 rewarding；
// 1002 的判定帧在阶段已变之后才结算，不造成伤害：只广播一次 attack_result、只进入一次 rewarding，不重置领奖截止。
// 两人都已经正常出手，所以谁也不收 wrong_phase。
func TestSameTickDoubleKillCountsOnce(t *testing.T) {
	room, sends := startFightRoom(t, phaseFighting, attackDamage, []int{1001, 1002}, []int{1001, 1002})
	room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1001, playerID: 1001}
	room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1002, playerID: 1002}
	stepTicks(t, room, 1+attackSpec().startup+1)
	room.inbox <- roomMsg{kind: roomMsgText, connID: 1001, playerID: 1001, data: "sync"}
	for _, p := range []int{1001, 1002} {
		events := readUntilSync(t, sends[p], "sync")
		if n := countType(events, "attack_result"); n != 1 {
			t.Errorf("player %d saw %d attack_result, want 1 (the second hit came after the boss died)", p, n)
		}
		if n := countType(events, "phase"); n != 1 {
			t.Errorf("player %d saw %d phase events, want exactly one rewarding", p, n)
		}
		wantWrong := 0
		wrong := 0
		for _, e := range events {
			if e.Code == "wrong_phase" {
				wrong++
			}
		}
		if wrong != wantWrong {
			t.Errorf("player %d got %d wrong_phase, want %d", p, wrong, wantWrong)
		}
	}
}

// 执行时重新检查当前连接：动作放进缓冲后、执行前，这个玩家换了设备，旧连接的动作不能冒充新连接执行。
func TestBufferedActionFromReplacedConnectionIsDropped(t *testing.T) {
	room, _ := startFightRoom(t, phaseFighting, bossMaxHP, []int{1001}, []int{1001})
	room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1001, playerID: 1001}
	newSend := make(chan protocol.ResponseJson, 32)
	joined := make(chan JoinResult, 1)
	room.inbox <- roomMsg{kind: roomMsgJoin, connID: 77, playerID: 1001, joined: joined, kicked: make(chan KickReason, 1), send: newSend}
	select {
	case <-joined:
	case <-time.After(2 * time.Second):
		t.Fatal("replacement join was not confirmed")
	}
	stepTicks(t, room, 1)
	room.inbox <- roomMsg{kind: roomMsgText, connID: 77, playerID: 1001, data: "sync"}
	if events := readUntilSync(t, newSend, "sync"); countType(events, "attack_result") != 0 {
		t.Errorf("new connection saw %+v, want the old connection's buffered attack dropped", events)
	}
}

// 没有注入 tick 源时，房间自己按 ticksPerSecond 跑：一条动作在一两个 tick 的时间内生效。
func TestRealTickerDrivesActions(t *testing.T) {
	room := New("room_1", Config{})
	room.phase = phaseFighting
	room.boss.hp = bossMaxHP
	room.roster[1001] = struct{}{}
	room.players[1001] = &playerState{hp: playerMaxHP} // hp 0 表示死亡（3c-5）
	send := make(chan protocol.ResponseJson, 32)
	room.playerConn[1001] = 1001
	room.connSet[1001] = struct{}{}
	room.connKick[1001] = make(chan KickReason, 1)
	room.connSend[1001] = send
	room.players[1001].stamina = staminaMax
	go room.Run()
	t.Cleanup(func() { close(room.inbox); <-room.done })
	room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1001, playerID: 1001}
	select {
	case got := <-send:
		if got.Type != "action" || got.Tick < 1 {
			t.Errorf("got %+v, want the attack to start (action) on a tick >= 1", got)
		}
	case <-time.After(10 * time.Second / ticksPerSecond):
		t.Fatal("the real ticker did not run the buffered attack within a few ticks")
	}
}
