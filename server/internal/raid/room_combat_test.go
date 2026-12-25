package raid

import (
	"testing"

	"relicraid/internal/protocol"
)

// 动作表里攻击的时间轴：前摇 startup 个 tick、判定 active 个 tick、后摇 recovery 个 tick。
// 动作在 tick S 开始（这个 tick 只登记、不推进），第 k 个动作 tick 发生在 tick S+k：
// 伤害在第 startup+1 个动作 tick（判定的第一帧），第 total 个动作 tick 结束。
func attackSpec() actionSpec { return actionSpecs[roomMsgAttack] }
func attackTotal() int       { return attackSpec().total() }

// startCombatRoom 启动一个处在 fighting 阶段、手动推进 tick 的房间。名单上的人都在线、满耐力。
// setup 在 go Run() 之前修改房间（改耐力、位置等），之后房间归房间 G。
func startCombatRoom(t *testing.T, players []int, bossHP int, setup func(*Room)) (*Room, map[int]chan protocol.ResponseJson) {
	t.Helper()
	room, sends := startFightRoomStopped(t, phaseFighting, players, players)
	room.boss.hp = bossHP
	for _, p := range players {
		room.players[p].stamina = staminaMax
	}
	if setup != nil {
		setup(room)
	}
	go room.Run()
	t.Cleanup(func() { close(room.inbox); <-room.done })
	return room, sends
}

func sendAttack(room *Room, player int) {
	room.inbox <- roomMsg{kind: roomMsgAttack, connID: player, playerID: player}
}

// drain 取出这条下行队列里此刻已有的全部事件。只在 stepTicks 之后调用：那时房间已经把这些 tick 处理完了。
func drain(send <-chan protocol.ResponseJson) []protocol.ResponseJson {
	var events []protocol.ResponseJson
	for {
		select {
		case e := <-send:
			events = append(events, e)
		default:
			return events
		}
	}
}

// stepAndDrain 推进 n 个 tick，返回这期间推给 send 的事件。及时取走，免得下行队列积满 32 条被当成慢客户端踢掉。
func stepAndDrain(t *testing.T, room *Room, send <-chan protocol.ResponseJson, n int) []protocol.ResponseJson {
	t.Helper()
	stepTicks(t, room, n)
	return drain(send)
}

func ofType(events []protocol.ResponseJson, typ string) []protocol.ResponseJson {
	var out []protocol.ResponseJson
	for _, e := range events {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

func wantAction(t *testing.T, e protocol.ResponseJson, player int, tick int64, stamina int) {
	t.Helper()
	if e.Type != "action" || e.Action != "attack" || e.PlayerID != player || e.Tick != tick || e.Stamina == nil || *e.Stamina != stamina {
		t.Fatalf("got %+v (stamina %v), want action attack by %d on tick %d with stamina %d", e, derefInt(e.Stamina), player, tick, stamina)
	}
}

func derefInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func ticksOf(events []protocol.ResponseJson) []int64 {
	var out []int64
	for _, e := range events {
		out = append(out, e.Tick)
	}
	return out
}

// 出手那一刻扣耐力并广播 action；伤害等到判定的第一帧才发生，之前什么都不发生。
func TestAttackHitsOnFirstActiveTick(t *testing.T) {
	room, sends := startCombatRoom(t, []int{1001, 1002}, bossMaxHP, nil)
	s := attackSpec()
	sendAttack(room, 1001)
	events := stepAndDrain(t, room, sends[1001], 1)
	if len(events) != 1 {
		t.Fatalf("on the input tick got %+v, want only the action event", events)
	}
	wantAction(t, events[0], 1001, 1, staminaMax-s.stamina)

	if events := stepAndDrain(t, room, sends[1001], s.startup); len(events) != 0 {
		t.Fatalf("during the wind-up got %+v, want nothing (no damage before the active frames)", events)
	}
	events = stepAndDrain(t, room, sends[1001], 1)
	hitTick := int64(1 + s.startup + 1)
	if len(events) != 1 || events[0].Type != "attack_result" || events[0].Tick != hitTick || events[0].BossHP == nil || *events[0].BossHP != bossMaxHP-attackDamage {
		t.Fatalf("on the first active tick got %+v, want one attack_result on tick %d with boss_hp %d", events, hitTick, bossMaxHP-attackDamage)
	}
	// 另一个人看到同样的事件（广播）。
	other := drain(sends[1002])
	if len(ofType(other, "action")) != 1 || len(ofType(other, "attack_result")) != 1 {
		t.Errorf("the other player saw %+v, want the same action and attack_result", other)
	}
}

// 预输入：动作结束前的最后 preInputWindow 个 tick 里按的键进预输入槽，更早按的丢掉；
// 槽只放一条，后按的丢掉；当前动作结束的那个 tick，槽里的动作开始。
func TestPreInputWindowAndSingleSlot(t *testing.T) {
	room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, nil)
	s, total := attackSpec(), attackTotal()
	// 动作在 tick 1 开始，tick T 时已经走了 T-1 个动作 tick，还剩 total-(T-1) 个。
	dropTick := total - preInputWindow      // 还剩 preInputWindow+1 个：窗口还没打开
	queueTick := total - preInputWindow + 1 // 还剩 preInputWindow 个：窗口刚打开
	endTick := 1 + total

	sendAttack(room, 1001)
	events := stepAndDrain(t, room, sends[1001], 1)
	events = append(events, stepAndDrain(t, room, sends[1001], dropTick-2)...)
	sendAttack(room, 1001) // tick dropTick：太早，丢掉
	events = append(events, stepAndDrain(t, room, sends[1001], 1)...)
	sendAttack(room, 1001) // tick queueTick：进预输入槽
	events = append(events, stepAndDrain(t, room, sends[1001], 1)...)
	sendAttack(room, 1001) // 槽已满，丢掉
	events = append(events, stepAndDrain(t, room, sends[1001], 1)...)
	events = append(events, stepAndDrain(t, room, sends[1001], endTick-(queueTick+1))...)
	// 第二刀整段打完，再多等几个 tick：不能冒出第三刀。
	events = append(events, stepAndDrain(t, room, sends[1001], total+5)...)

	actions := ofType(events, "action")
	if got := ticksOf(actions); len(got) != 2 || got[0] != 1 || got[1] != int64(endTick) {
		t.Fatalf("actions started on ticks %v, want [1 %d]: the early press is dropped, the one in the window runs when the first attack ends, the extra one is dropped", got, endTick)
	}
	wantAction(t, actions[1], 1001, int64(endTick), staminaMax-2*s.stamina)
	hits := ticksOf(ofType(events, "attack_result"))
	if len(hits) != 2 || hits[0] != int64(1+s.startup+1) || hits[1] != int64(endTick+s.startup+1) {
		t.Errorf("hits on ticks %v, want [%d %d]", hits, 1+s.startup+1, endTick+s.startup+1)
	}
}

// 窗口边界：还剩恰好 preInputWindow 个 tick 时按的键要进槽。上一个测试在边界和边界后一 tick 各按一次，
// 窗口晚开一帧时后一次会顶上，结果看不出差别；这里只在边界按一次。
func TestPreInputAcceptedOnFirstWindowTick(t *testing.T) {
	room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, nil)
	total := attackTotal()
	queueTick := total - preInputWindow + 1
	endTick := 1 + total

	sendAttack(room, 1001)
	events := stepAndDrain(t, room, sends[1001], queueTick-1)
	sendAttack(room, 1001) // tick queueTick：还剩 preInputWindow 个，窗口刚打开
	events = append(events, stepAndDrain(t, room, sends[1001], endTick-queueTick+1)...)

	if got := ticksOf(ofType(events, "action")); len(got) != 2 || got[1] != int64(endTick) {
		t.Fatalf("actions started on ticks %v, want [1 %d]: a press with exactly %d ticks left must be pre-input", got, endTick, preInputWindow)
	}
}

// 耐力只要大于 0 就能出手，扣完最低到 0、不会变负；耐力为 0 时按的键不进预输入槽。
// 动作结束后要等 staminaRegenDelay 个 tick 才开始恢复，之后每 tick 恢复 staminaRegenPerTick。
func TestStaminaFloorAndNoPreInputWhenExhausted(t *testing.T) {
	s, total := attackSpec(), attackTotal()
	room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, func(r *Room) { r.players[1001].stamina = s.stamina / 2 })
	queueTick := total - preInputWindow + 1
	endTick := 1 + total
	firstRegenTick := endTick + staminaRegenDelay + 1

	sendAttack(room, 1001)
	events := stepAndDrain(t, room, sends[1001], 1)
	wantAction(t, ofType(events, "action")[0], 1001, 1, 0) // 只剩一半也能出手，扣到 0 为止

	events = stepAndDrain(t, room, sends[1001], queueTick-2)
	sendAttack(room, 1001) // 在窗口里按，但耐力是 0：不进槽
	events = append(events, stepAndDrain(t, room, sends[1001], 1)...)
	events = append(events, stepAndDrain(t, room, sends[1001], firstRegenTick-1-queueTick-1)...)
	sendAttack(room, 1001) // tick firstRegenTick-1：还没开始恢复，耐力仍是 0
	events = append(events, stepAndDrain(t, room, sends[1001], 1)...)
	if actions := ofType(events, "action"); len(actions) != 0 {
		t.Fatalf("with 0 stamina got actions %+v, want none (no pre-input, no attack before regen starts)", actions)
	}

	sendAttack(room, 1001) // tick firstRegenTick：恢复了 1 点，可以出手
	events = stepAndDrain(t, room, sends[1001], 1)
	actions := ofType(events, "action")
	if len(actions) != 1 {
		t.Fatalf("on the first regen tick got %+v, want one action", events)
	}
	wantAction(t, actions[0], 1001, int64(firstRegenTick), 0)
}

// 恢复速度和上限：动作结束后等 staminaRegenDelay，然后每 tick +staminaRegenPerTick，最多到 staminaMax。
func TestStaminaRegenRateAndCap(t *testing.T) {
	s, total := attackSpec(), attackTotal()
	room, sends := startCombatRoom(t, []int{1001, 1002}, bossMaxHP*10, func(r *Room) { r.players[1002].stamina = staminaMax - 5 })
	endTick := 1 + total
	firstRegenTick := endTick + staminaRegenDelay + 1
	attackTick := firstRegenTick + 9 // 已经恢复了 10 个 tick

	sendAttack(room, 1001)
	stepAndDrain(t, room, sends[1001], attackTick-1)
	sendAttack(room, 1001)
	sendAttack(room, 1002) // 1002 一直没动：从 95 恢复，封顶 100
	events := stepAndDrain(t, room, sends[1001], 1)
	actions := ofType(events, "action")
	if len(actions) != 2 {
		t.Fatalf("got %+v, want two actions", events)
	}
	wantAction(t, actions[0], 1001, int64(attackTick), staminaMax-s.stamina+10*staminaRegenPerTick-s.stamina)
	wantAction(t, actions[1], 1002, int64(attackTick), staminaMax-s.stamina)
}

// 攻击期间不走路：按着方向键也站定，moveDir 照常记着；攻击结束后的下一个 tick 接着走。
func TestWalkingPausedDuringAttack(t *testing.T) {
	total := attackTotal()
	room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, func(r *Room) { r.players[1001].pos = vector2{20, 20} })
	sendMove(room, 1001, 1, 0)
	sendAttack(room, 1001)
	events := stepAndDrain(t, room, sends[1001], 1) // tick 1：先走一步，再出手
	if len(events) != 2 || events[0].Type != "pos" || events[1].Type != "action" {
		t.Fatalf("tick 1 got %+v, want pos then action (walk first, then actions)", events)
	}
	if poses := ofType(stepAndDrain(t, room, sends[1001], total), "pos"); len(poses) != 0 {
		t.Fatalf("during the attack got pos events %+v, want none", poses)
	}
	poses := ofType(stepAndDrain(t, room, sends[1001], 1), "pos")
	if len(poses) != 1 || poses[0].Tick != int64(1+total+1) || !nearly(poses[0].Pos.X, 20+2*stepDist) {
		t.Fatalf("after the attack got %+v, want walking to resume on tick %d", poses, 1+total+1)
	}
}

// 换阶段清空预输入：预输入了一刀，boss 在这一刀开始前被打死（进入 rewarding），这一刀不再出手。
// 正在进行的动作照常做完，但判定帧落在 fighting 之外就不造成伤害。
func TestPhaseChangeClearsPreInput(t *testing.T) {
	s, total := attackSpec(), attackTotal()
	room, sends := startCombatRoom(t, []int{1001, 1002}, 2*attackDamage, nil)
	queueTick := total - preInputWindow + 1
	kill := 6 // 1002 在 tick 6 出手，伤害在 tick 6+startup+1，早于 1001 第一刀结束
	if kill+s.startup+1 <= queueTick || kill+s.startup+1 >= 1+total {
		t.Fatalf("test timing assumption broken by the action table: kill hit on tick %d must fall between %d and %d", kill+s.startup+1, queueTick, 1+total)
	}

	sendAttack(room, 1001)
	events := stepAndDrain(t, room, sends[1001], 1)
	events = append(events, stepAndDrain(t, room, sends[1001], kill-2)...)
	sendAttack(room, 1002)
	events = append(events, stepAndDrain(t, room, sends[1001], 1)...)
	events = append(events, stepAndDrain(t, room, sends[1001], queueTick-kill-1)...)
	sendAttack(room, 1001) // 进预输入槽（此刻还在 fighting）
	events = append(events, stepAndDrain(t, room, sends[1001], 1)...)
	events = append(events, stepAndDrain(t, room, sends[1001], 2*total)...)

	if got := ofType(events, "phase"); len(got) != 1 || got[0].Phase != "rewarding" {
		t.Fatalf("phase events %+v, want one rewarding", got)
	}
	actions := ofType(events, "action")
	if len(actions) != 2 {
		t.Errorf("actions %+v, want only the two attacks started in fighting; the pre-input must be cleared by the phase change", actions)
	}
	if hits := ofType(events, "attack_result"); len(hits) != 2 {
		t.Errorf("attack results %+v, want two (1001's first hit, 1002's kill)", hits)
	}
}

// 换设备接替也清空预输入：旧设备排上的一刀，不能在新设备上自己冒出来。
// （执行时复查"是不是当前连接"也会挡住它；两道防线任一道都不能漏。）
func TestReplacementClearsPreInput(t *testing.T) {
	total := attackTotal()
	room, _ := startCombatRoom(t, []int{1001}, bossMaxHP*10, nil)
	queueTick := total - preInputWindow + 1
	sendAttack(room, 1001)
	stepTicks(t, room, queueTick-1)
	sendAttack(room, 1001)
	stepTicks(t, room, 1) // 进了预输入槽

	newSend := make(chan protocol.ResponseJson, 32)
	joined := make(chan JoinResult, 1)
	room.inbox <- roomMsg{kind: roomMsgJoin, connID: 77, playerID: 1001, joined: joined, kicked: make(chan KickReason, 1), send: newSend}
	<-joined
	if actions := ofType(stepAndDrain(t, room, newSend, 2*total), "action"); len(actions) != 0 {
		t.Errorf("after the replacement got actions %+v, want the old device's pre-input dropped", actions)
	}
}

// 新玩家满耐力进场。
func TestNewPlayerHasFullStamina(t *testing.T) {
	room := New("room_1", Config{})
	joined := make(chan JoinResult, 1)
	room.inbox <- roomMsg{kind: roomMsgJoin, connID: 41, playerID: 1001, joined: joined, kicked: make(chan KickReason, 1), send: make(chan protocol.ResponseJson, 32)}
	manualTicks(room)
	go room.Run()
	<-joined
	close(room.inbox)
	<-room.done
	if got := room.players[1001].stamina; got != staminaMax {
		t.Errorf("new player stamina=%d, want %d", got, staminaMax)
	}
}
