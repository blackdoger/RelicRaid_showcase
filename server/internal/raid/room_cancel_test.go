package raid

import "testing"

// 取消窗口：动作的最后 cancelable 个动作 tick 可以被取消。
// 只有翻滚有窗口（起身那 4 帧），攻击没有。进入窗口后每个 tick 按这个顺序看：
//   - 槽里有动作（翻滚或攻击）→ 立刻开始它，不管按没按方向（翻滚后摇出刀暂代魂系的翻滚攻击，
//     接入客户端后换成专门的招式）；
//   - 槽空且按着方向 → 这一 tick 结束动作，下一个 tick 开始走；
//   - 窗口里新按的翻滚（槽空、有耐力）→ 立刻开始，不进槽。
//
// 取消也是结束：耐力恢复延迟从取消的那个 tick 算起。
//
// 时间轴：翻滚在 tick 1 开始，tick 1+k 是第 k 个动作 tick；窗口第一帧是第 total-cancelable+1 个。
func rollWindowTick() int {
	return 1 + (rollTotal() - rollSpec().cancelable + 1)
}

func TestCancelableValues(t *testing.T) {
	if got := rollSpec().cancelable; got != 4 {
		t.Errorf("roll cancelable=%d, want 4 (the stand-up frames)", got)
	}
	if got := attackSpec().cancelable; got != 0 {
		t.Errorf("attack cancelable=%d, want 0 (attacks cannot be cancelled)", got)
	}
}

// 取消窗口是动作的最后 cancelable 个动作 tick。攻击、空闲都不在窗口里。
func TestInCancelWindow(t *testing.T) {
	s, total := rollSpec(), rollTotal()
	for f := 0; f <= total; f++ {
		want := f > total-s.cancelable
		if got := inCancelWindow(&playerState{action: roomMsgRoll, actionFrame: f}); got != want {
			t.Errorf("rolling on frame %d: inCancelWindow=%t, want %t", f, got, want)
		}
	}
	for f := 0; f <= attackTotal(); f++ {
		if inCancelWindow(&playerState{action: roomMsgAttack, actionFrame: f}) {
			t.Errorf("attacking on frame %d is cancelable, want not", f)
		}
	}
	if inCancelWindow(&playerState{}) {
		t.Error("an idle player is in a cancel window, want not")
	}
}

// 一直按着方向翻滚：在窗口第一帧结束，下一个 tick 开始走；耐力恢复延迟从取消的 tick 算起。
func TestMoveCancelsRollRecovery(t *testing.T) {
	room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, func(r *Room) { r.players[1001].pos = vector2{20, 20} })
	window := rollWindowTick()
	sendMove(room, 1001, 1, 0)
	sendRoll(room, 1001)
	stepAndDrain(t, room, sends[1001], 1)
	events := stepAndDrain(t, room, sends[1001], window-1) // 到窗口第一帧：取消，这一 tick 不走
	for _, e := range ofType(events, "pos") {
		if e.Tick >= int64(window) {
			t.Fatalf("walked on tick %d, want walking to start on tick %d (the tick after the cancel)", e.Tick, window+1)
		}
	}
	poses := ofType(stepAndDrain(t, room, sends[1001], 1), "pos")
	if len(poses) != 1 || poses[0].Tick != int64(window+1) || !nearly(poses[0].Pos.X, 20+2*stepDist+rollDistance) {
		t.Fatalf("on tick %d got %+v, want one walking step: holding a direction cancels the stand-up", window+1, poses)
	}

	sendMove(room, 1001, 0, 0)
	attackTick := window + staminaRegenDelay + 1 + 9 // 从取消的 tick 起等满延迟，再恢复 10 个 tick
	stepAndDrain(t, room, sends[1001], attackTick-1-(window+1))
	sendAttack(room, 1001)
	actions := ofType(stepAndDrain(t, room, sends[1001], 1), "action")
	if len(actions) != 1 {
		t.Fatalf("got %+v, want one attack", actions)
	}
	want := staminaMax - rollSpec().stamina + 10*staminaRegenPerTick - attackSpec().stamina
	if actions[0].Stamina == nil || *actions[0].Stamina != want {
		t.Errorf("stamina after the attack %v, want %d: the regen delay counts from the cancel tick", derefInt(actions[0].Stamina), want)
	}
}

// 窗口里按翻滚（槽是空的）：立刻开始，不等起身做完。
func TestRollInCancelWindowStartsImmediately(t *testing.T) {
	room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, nil)
	pressTick := rollWindowTick() + 1 // 窗口第二帧
	sendRoll(room, 1001)
	events := stepAndDrain(t, room, sends[1001], pressTick-1)
	sendRoll(room, 1001)
	events = append(events, stepAndDrain(t, room, sends[1001], rollTotal()+2)...)
	if got := actionTicks(events, "roll"); len(got) != 2 || got[1] != int64(pressTick) {
		t.Fatalf("rolls started on ticks %v, want [1 %d]", got, pressTick)
	}
	if s := ofType(events, "action")[1].Stamina; s == nil || *s != staminaMax-2*rollSpec().stamina {
		t.Errorf("stamina after the second roll %v, want %d", derefInt(s), staminaMax-2*rollSpec().stamina)
	}
}

// 起身之前预输入的翻滚，在窗口第一帧接上（不是等到第 total 帧）。
func TestPreInputRollFiresAtWindowStart(t *testing.T) {
	room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, nil)
	pressTick := 1 + rollTotal() - preInputWindow + 1 // 已进预输入窗口，但还没到取消窗口。
	sendRoll(room, 1001)
	events := stepAndDrain(t, room, sends[1001], pressTick-1)
	sendRoll(room, 1001)
	events = append(events, stepAndDrain(t, room, sends[1001], rollTotal())...)
	if got := actionTicks(events, "roll"); len(got) != 2 || got[1] != int64(rollWindowTick()) {
		t.Fatalf("rolls started on ticks %v, want [1 %d]", got, rollWindowTick())
	}
}

// 翻滚中预输入的攻击在窗口第一帧出刀，和按不按方向无关（同一个预输入不能因为手指位置差 3 帧）。
func TestQueuedAttackFiresAtWindowStart(t *testing.T) {
	for _, held := range []bool{false, true} {
		room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, func(r *Room) { r.players[1001].pos = vector2{20, 20} })
		if held {
			sendMove(room, 1001, 1, 0)
		}
		sendRoll(room, 1001)
		attackPress := 1 + rollTotal() - preInputWindow + 1 // 同上：已进预输入窗口、还没到取消窗口
		events := stepAndDrain(t, room, sends[1001], attackPress-1)
		sendAttack(room, 1001)
		events = append(events, stepAndDrain(t, room, sends[1001], rollTotal())...)
		if got := actionTicks(events, "attack"); len(got) != 1 || got[0] != int64(rollWindowTick()) {
			t.Errorf("direction held=%t: attacks started on ticks %v, want [%d]", held, got, rollWindowTick())
		}
		for _, e := range ofType(events, "pos") {
			if e.Tick >= int64(rollWindowTick()) {
				t.Errorf("direction held=%t: walked on tick %d, want no walking while attacking", held, e.Tick)
			}
		}
	}
}

// 窗口里新按的是攻击：它进预输入槽，下一个 tick 由推进段接上——出的是攻击，不是翻滚。
// "窗口里立刻开始"只针对新按的翻滚；要看的是按了什么键（message.kind），不是正在做什么动作。
func TestAttackPressedInCancelWindowIsAnAttack(t *testing.T) {
	room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, nil)
	pressTick := rollWindowTick() + 1 // 窗口第二帧
	sendRoll(room, 1001)
	events := stepAndDrain(t, room, sends[1001], pressTick-1)
	sendAttack(room, 1001)
	events = append(events, stepAndDrain(t, room, sends[1001], 2)...)
	if got := actionTicks(events, "roll"); len(got) != 1 {
		t.Errorf("rolls started on ticks %v, want only the first: pressing attack must not start a roll", got)
	}
	if got := actionTicks(events, "attack"); len(got) != 1 || got[0] != int64(pressTick+1) {
		t.Errorf("attacks started on ticks %v, want [%d] (queued, then taken out on the next tick)", got, pressTick+1)
	}
}

// 窗口里按翻滚但耐力是 0：不取消，起身照常做完。
func TestCancelRollNeedsStamina(t *testing.T) {
	room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, func(r *Room) { r.players[1001].stamina = rollSpec().stamina })
	sendRoll(room, 1001)
	events := stepAndDrain(t, room, sends[1001], rollWindowTick())
	sendRoll(room, 1001)
	events = append(events, stepAndDrain(t, room, sends[1001], rollTotal())...)
	if got := actionTicks(events, "roll"); len(got) != 1 {
		t.Errorf("rolls started on ticks %v, want only the first: no stamina left to cancel into another", got)
	}
}
